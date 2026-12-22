package model

import (
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 绑定的归属从已落库的业务行推导，不能相信图内声称的用户、空间或素材 ID。
type storageScope struct {
	UserId int
	TeamId int
}

func (p *storageProjection) assetScope(tx *gorm.DB, table string) (storageScope, error) {
	scope := storageScope{UserId: p.UserId, TeamId: p.TeamId}
	var query *gorm.DB
	switch table {
	case "canvas":
		if p.ProjectId > 0 {
			query = tx.Table("project").Select("team_id").Where("id = ?", p.ProjectId)
		}
	case "canvas_version", "canvas_timeline":
		query = tx.Table("canvas c").Select("p.team_id").
			Joins("JOIN project p ON p.id = c.project_id").Where("c.id = ?", p.CanvasId)
	case "subject_version":
		query = tx.Table("subject").Select("user_id", "team_id").Where("id = ?", p.SubjectId)
	case "generation_batch_item":
		query = tx.Table("generation_batch").Select("user_id", "team_id").Where("id = ?", p.BatchId)
	case "skill", "skill_version", "work", "work_version":
		// 技能的 team_id 表示临时分享目标，不能作为作者的团队授权。
		scope.TeamId = 0
		if p.UserId > 0 {
			query = tx.Table("team_member").Select("team_id").Where("user_id = ?", p.UserId)
		}
	}
	if query != nil {
		if err := query.Limit(1).Find(&scope).Error; err != nil {
			return storageScope{}, err
		}
	}
	return scope, nil
}

func (s storageScope) owns(a Asset) bool {
	return s.UserId > 0 && a.UserId == s.UserId || s.TeamId > 0 && a.TeamId == s.TeamId
}

// 团队里的老共享主体可能引用作者个人图片。只承认该作者在本团队实际
// 共享的主体中的引用，不能因两个用户在同一团队就引用对方任意个人素材。
func (s storageScope) sharedInputs(tx *gorm.DB, assets map[int]Asset) (map[int]bool, error) {
	var authors []int
	if s.TeamId > 0 {
		for _, a := range assets {
			if a.TeamId == 0 && a.UserId > 0 && !s.owns(a) {
				authors = append(authors, a.UserId)
			}
		}
	}
	if len(authors) == 0 {
		return nil, nil
	}
	var subjects []Subject
	if err := tx.Select("user_id", "cover_asset_id", "voice_asset_id", "refs", "looks").
		Where("team_id = ? AND shared = 1 AND user_id IN ?", s.TeamId, authors).Find(&subjects).Error; err != nil {
		return nil, err
	}
	shared := make(map[int]bool)
	for _, sub := range subjects {
		check := func(id int) {
			if a, ok := assets[id]; ok && a.TeamId == 0 && a.UserId == sub.UserId {
				shared[id] = true
			}
		}
		check(sub.CoverAssetId)
		check(sub.VoiceAssetId)
		for _, ref := range sub.ParseRefs() {
			check(ref.AssetId)
		}
		for _, look := range sub.Variants() {
			for _, ref := range look.Refs {
				check(ref.AssetId)
			}
		}
	}
	return shared, nil
}

// 其他标签先彻删时，锁定读已找不到素材行。必须在权限过滤清空陌生 ID 前
// 复核原件的退役凭证。保留旧图原有的引用和无法核实的历史编号。
func (p *storageProjection) checkRetiredInputs(tx *gorm.DB, refs bindingSet, assets map[int]Asset) error {
	var missing []int
	for _, r := range refs {
		if r.Active && r.RequiresAsset && r.AssetId > 0 && assets[r.AssetId].Id == 0 && !p.priorAssets[r.AssetId] {
			missing = append(missing, r.AssetId)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	// 保存事务可能已有旧快照，和读取素材行一样使用当前读。
	var retired []int
	if err := tx.Model(&StorageFileRef{}).Clauses(clause.Locking{Strength: "SHARE"}).
		Where("owner_type='asset' AND owner_id IN ? AND slot='original' AND active=0 AND file_id>0", missing).
		Order("owner_id").Limit(1).Pluck("owner_id", &retired).Error; err != nil {
		return err
	}
	if len(retired) > 0 {
		return ErrAssetInTrash
	}
	return nil
}

func (p *storageProjection) checkAssetScope(tx *gorm.DB, table string, refs bindingSet, assets map[int]Asset) error {
	var foreign bool
	for _, ref := range refs {
		if ref.AssetId > 0 && (p.UserId == 0 || assets[ref.AssetId].UserId != p.UserId) {
			foreign = true
			break
		}
	}
	if !foreign {
		return nil
	}
	scope, err := p.assetScope(tx, table)
	if err != nil {
		return err
	}
	shared, err := scope.sharedInputs(tx, assets)
	if err != nil {
		return err
	}
	for slot, ref := range refs {
		if ref.AssetId == 0 || scope.owns(assets[ref.AssetId]) || shared[ref.AssetId] {
			continue
		}
		// 历史资料可能经历过移交、退出、换空间。已存在的依赖只阻止误删，
		// 不按猜测绑定文件，更不能让本次新填入的陌生 ID 锁住其他用户。
		delete(assets, ref.AssetId)
		if ref.RequiresAsset && p.priorAssets[ref.AssetId] {
			ref.URLHash = ""
		} else {
			ref = StorageFileRef{Slot: slot}
		}
		refs[slot] = ref
	}
	return nil
}

// 用户可自由编辑画布 JSON。即使拼入一个真实的存储地址，也只在该文件
// 确实属于本用户或当前空间的情况下建立文件 ID 关联。
func (p *storageProjection) filterGraphFiles(tx *gorm.DB, table string, refs bindingSet, files map[string]int) error {
	var ids []int
	for slot, ref := range refs {
		if id := files[ref.URLHash]; id > 0 && strings.HasPrefix(slot, "media.") {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	scope, err := p.assetScope(tx, table)
	if err != nil {
		return err
	}
	var rows []Asset
	if err := tx.Unscoped().Select("user_id", "team_id", "file_id", "cover_file_id").
		Where("file_id IN ? OR cover_file_id IN ?", ids, ids).Find(&rows).Error; err != nil {
		return err
	}
	allowed := map[int]bool{}
	for _, a := range rows {
		if scope.owns(a) {
			allowed[a.FileId], allowed[a.CoverFileId] = true, true
		}
	}
	for slot, ref := range refs {
		if id := files[ref.URLHash]; id > 0 && strings.HasPrefix(slot, "media.") && !allowed[id] {
			refs[slot] = StorageFileRef{Slot: slot}
		}
	}
	return nil
}
