package model

import (
	"errors"
	"strings"

	"easytv-api/common"
	"gorm.io/gorm"
)

// 新版加工文件按登记期限巡检。旧附件需明确标注辅助用途，不能根据文件名推断。
const MediaRetentionSeconds int64 = 7 * 24 * 60 * 60

func (a *Asset) dueForRecycle(now int64, attachments bool) bool {
	return a != nil && a.Id > 0 && a.UserId > 0 && a.TeamId >= 0 &&
		a.Source == AssetSourceMedia && a.LibraryCategory == "" && a.ImportFrom == 0 &&
		(a.Purpose == "" || (attachments && a.IsAuxiliary())) &&
		!a.DeletedAt.Valid && a.FileId > 0 && a.StorageKey != "" && a.Url != "" && a.Size > 0 &&
		a.CreatedAt > 0 && a.CreatedAt <= now-MediaRetentionSeconds &&
		((a.RecycleAfter >= a.CreatedAt+MediaRetentionSeconds && a.RecycleAfter <= now) ||
			(attachments && a.IsAuxiliary() && a.RecycleAfter == 0))
}

// 调用方已锁定资产。原始文件、归属和绑定必须能互相印证。弱引用（例如已发布
// 技能的媒体快照）、仅地址引用及最近解除的引用也阻止自动回收。
func recycleProof(tx *gorm.DB, a *Asset, now int64) (bool, error) {
	if !StorageTrackingEnabled(tx) {
		return false, nil
	}
	var f StorageFile
	err := tx.Where("id = ? AND state = ?", a.FileId, FileReady).Take(&f).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var refs []StorageFileRef
	if err := tx.Where("(asset_id = ? OR file_id = ? OR url_hash = ?) AND (active = ? OR updated_at >= ?)", a.Id, f.Id, f.URLHash, true, now-MediaRetentionSeconds).
		Limit(2).Find(&refs).Error; err != nil {
		return false, err
	}
	if len(refs) != 1 || !matchesPurgeBinding(*a, f, refs[0], false) {
		return false, nil
	}
	var n int64
	if err := tx.Model(&AssetFavorite{}).Where("asset_id = ?", a.Id).Count(&n).Error; err != nil || n != 0 {
		return false, err
	}
	if err := tx.Model(&AssetGrant{}).Where("from_asset_id = ? AND active = ?", a.Id, true).Count(&n).Error; err != nil || n != 0 {
		return false, err
	}
	// 旧头像可能仅出现在用户设置中。无法读取时保留。
	if a.IsAuxiliary() && a.TeamId == 0 {
		var u User
		if err := tx.Unscoped().Select("id", "setting").Where("id = ?", a.UserId).Take(&u).Error; err != nil {
			return false, err
		}
		avatar, valid := parseSettingAvatar(u.Setting)
		if !valid || strings.Contains(avatar, a.StorageKey) || avatar == a.Url {
			return false, nil
		}
	}
	return true, nil
}

// RecycleUnusedMedia 每次只取一页，按 ID 前进，避免被长期使用的文件挡住后续候选。
// 发现阶段不决定去留。每个空间在独立事务中重新加锁、核验历史引用和软删除。
func RecycleUnusedMedia(after int) (int, int, error) {
	if !StorageTrackingEnabled(DB) {
		return after, 0, ErrAssetCheckIncomplete
	}
	const limit = 100
	var rows []Asset
	if err := DB.Select("id", "user_id", "team_id").Where("id > ? AND source = ? AND ((recycle_after > 0 AND recycle_after <= ?) OR (purpose='auxiliary' AND COALESCE(recycle_after,0)=0 AND created_at>0 AND created_at<=?)) AND COALESCE(library_category,'') = '' AND file_id > 0", after, AssetSourceMedia, common.GetTimestamp(), common.GetTimestamp()-MediaRetentionSeconds).
		Order("id").Limit(limit).Find(&rows).Error; err != nil {
		return after, 0, err
	}
	type scope struct{ user, team int }
	groups := map[scope][]int{}
	for _, a := range rows {
		if a.UserId > 0 && a.TeamId >= 0 {
			key := scope{a.UserId, a.TeamId}
			groups[key] = append(groups[key], a.Id)
		}
	}
	next, count := 0, 0
	if len(rows) == limit {
		next = rows[len(rows)-1].Id
	}
	var failure error
	for key, ids := range groups {
		result, err := inspectAssets(key.user, key.team, ids, expiredMediaTrash)
		if err != nil {
			failure = err
			continue
		}
		count += len(result.Trashed)
	}
	return next, count, failure
}
