package main

import (
	"encoding/json"
	"errors"
	"strings"

	"easytv-api/constant"
	"easytv-api/model"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var changed = errors.New("资产绑定或跟踪投影未通过复核")

// asset 没有统一 updated_at。旧内容与变更日志水位一起比对，不接受只靠 ID、URL 或文件名匹配。
func fingerprint(a *model.Asset) string {
	b, err := json.Marshal([]any{a.Id, a.UserId, a.TeamId, a.ProjectId, a.CreatedAt, a.TaskId, a.ImportFrom, a.Source, a.Type, a.Name, a.Url, a.StorageKey, a.Size, a.CoverUrl, a.CoverFileId, a.Mime, a.Width, a.Height, a.Duration, a.OutputKey})
	if err != nil {
		return ""
	}
	return hash(string(b))
}

func eligible(a *model.Asset, v mapping) bool {
	if a.Id != v.AssetID || a.UserId != v.UserID || a.TeamId != v.TeamID || a.DeletedAt.Valid || a.ImportFrom != 0 || a.Size <= 0 || a.CreatedAt <= 0 || a.Url == "" || strings.TrimSpace(a.Url) != a.Url || fingerprint(a) != v.Fingerprint {
		return false
	}
	switch a.Source {
	case model.AssetSourceUpload, model.AssetSourceGenerated, model.AssetSourceCompose, model.AssetSourceMedia:
		return true
	}
	return false
}

func matches(a *model.Asset, f *model.StorageFile, v mapping) bool {
	identity := []string{f.Provider, f.Instance, f.Bucket, f.StorageKey}
	for _, part := range identity {
		if strings.TrimSpace(part) == "" || strings.ContainsRune(part, 0) {
			return false
		}
	}
	return f.Id == v.FileID && f.State == model.FileReady && f.StorageKey == a.StorageKey && f.URLHash == hash(a.Url) && f.Size == a.Size && f.Checksum == v.Checksum && f.ObjectIdentity == v.Identity && hash(strings.Join(identity, "\x00")) == v.Identity
}

type query func() *gorm.DB

// 回填不能用来补发授权。仅原生资产可进入，带导入授权历史的行留待单独核对。
func authorized(q query, a *model.Asset) (bool, error) {
	var u model.User
	res := q().Select("id", "status").Where("id = ?", a.UserId).Limit(1).Find(&u)
	if res.Error != nil || u.Status != constant.UserStatusEnabled {
		return false, res.Error
	}
	if a.TeamId != 0 {
		var team model.Team
		if err := q().Select("id", "owner_id").Where("id = ?", a.TeamId).Limit(1).Find(&team).Error; err != nil || team.Id != a.TeamId {
			return false, err
		}
		var member model.TeamMember
		if err := q().Select("id", "role", "permission").Where("team_id = ? AND user_id = ?", a.TeamId, a.UserId).Limit(1).Find(&member).Error; err != nil {
			return false, err
		}
		owner := member.Role == model.TeamRoleOwner && team.OwnerId == a.UserId
		editor := member.Role == model.TeamRoleMember && (member.Permission == model.TeamPermAdmin || member.Permission == model.TeamPermEditor)
		if member.Id <= 0 || !(owner || editor) {
			return false, nil
		}
	}
	var grants []model.AssetGrant
	res = q().Select("id").Where("asset_id = ?", a.Id).Limit(1).Find(&grants)
	return len(grants) == 0, res.Error
}

// 不改封面。已有封面必须已受回调管理，且原始绑定不能是已撤销或不同的对象。
func inspectRefs(q query, a *model.Asset, v mapping) (model.StorageFileRef, bool, error) {
	var rows []model.StorageFileRef
	var original model.StorageFileRef
	if err := q().Where("owner_type = ? AND owner_id = ?", "asset", a.Id).Find(&rows).Error; err != nil {
		return original, false, err
	}
	coverOK := a.CoverUrl == "" && a.CoverFileId == 0
	for _, r := range rows {
		if !r.Active || r.AssetId != 0 || r.RequiresAsset {
			return original, false, nil
		}
		switch r.Slot {
		case "original":
			if original.Id != 0 || r.URLHash != hash(a.Url) || (r.FileId != 0 && r.FileId != v.FileID) {
				return original, false, nil
			}
			original = r
		case "cover":
			if a.CoverUrl == "" || r.URLHash != hash(a.CoverUrl) || r.FileId != a.CoverFileId {
				return original, false, nil
			}
			coverOK = true
		default:
			return original, false, nil
		}
	}
	return original, coverOK, nil
}

func bind(tx *gorm.DB, v mapping, apply bool) (string, error) {
	q := func() *gorm.DB {
		db := tx.Session(&gorm.Session{})
		if apply {
			db = db.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		return db
	}
	var a model.Asset
	// team_id 为 NULL 时拒绝把未知空间当作个人空间。GORM 默认作用域排除已软删除记录。
	res := q().Where("id = ? AND user_id = ? AND team_id = ?", v.AssetID, v.UserID, v.TeamID).Limit(1).Find(&a)
	if res.Error != nil || res.RowsAffected == 0 {
		return "not_visible", res.Error
	}
	if !eligible(&a, v) {
		return "source_changed", nil
	}
	if a.FileId != 0 && a.FileId != v.FileID {
		return "binding_conflict", nil
	}
	if ok, err := authorized(q, &a); err != nil || !ok {
		return "authorization_unconfirmed", err
	}
	var files []model.StorageFile
	if err := q().Where("url_hash = ? AND state = ?", hash(a.Url), model.FileReady).Limit(2).Find(&files).Error; err != nil {
		return "", err
	}
	if len(files) != 1 || !matches(&a, &files[0], v) {
		return "target_conflict", nil
	}
	// 其他资产（含回收站）已有同一主文件时，不能据此推断共享权限。
	var existing []model.Asset
	if err := q().Unscoped().Select("id").Where("file_id = ? AND id <> ?", v.FileID, a.Id).Limit(1).Find(&existing).Error; err != nil || len(existing) != 0 {
		return "binding_conflict", err
	}
	original, ok, err := inspectRefs(q, &a, v)
	if err != nil || !ok {
		return "binding_conflict", err
	}
	if a.FileId == v.FileID {
		if original.FileId == v.FileID {
			return "already_bound", nil
		}
		return "binding_conflict", nil
	}
	var latest model.StorageChange
	if err := q().Select("id").Where("owner_type = ? AND owner_id = ?", "asset", a.Id).Order("id DESC").Limit(1).Find(&latest).Error; err != nil {
		return "", err
	}
	if latest.Id != v.Revision {
		return "revision_changed", nil
	}
	if !apply {
		return "would_bind", nil
	}

	// 相同 URL 的已有引用会被同步回调保留，先在本事务内条件补齐无文件的原始槽。
	if original.Id != 0 && original.FileId == 0 {
		result := tx.Model(&model.StorageFileRef{}).Where("id = ? AND active = ? AND url_hash = ? AND COALESCE(file_id,0) = 0", original.Id, true, original.URLHash).Update("file_id", v.FileID)
		if result.Error != nil || result.RowsAffected != 1 {
			return "", changed
		}
	}
	result := tx.Model(&model.Asset{}).Where("id = ? AND user_id = ? AND team_id = ? AND COALESCE(file_id,0) = 0", a.Id, a.UserId, a.TeamId).Update("file_id", v.FileID)
	if result.Error != nil || result.RowsAffected != 1 {
		return "", changed
	}
	var after model.Asset
	if err := q().Where("id = ?", a.Id).Take(&after).Error; err != nil || after.FileId != v.FileID || !eligible(&after, v) {
		return "", changed
	}
	ref, ok, err := inspectRefs(q, &after, v)
	if err != nil || !ok || ref.FileId != v.FileID {
		return "", changed
	}
	var audit model.StorageChange
	if err := q().Select("id").Where("owner_type = ? AND owner_id = ? AND id > ?", "asset", a.Id, v.Revision).Limit(1).Find(&audit).Error; err != nil || audit.Id == 0 {
		return "", changed
	}
	return "bound", nil
}
