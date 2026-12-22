package model

import (
	"context"
	"strconv"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 草稿在同一事务中锁定画布、素材再写入短时保护。active 始终为 false，
// 避免未保存的内容永久占用文件，或成为跨项目、跨空间访问凭证。
func LockDraftCanvas(tx *gorm.DB, user, team, canvas int) error {
	if user <= 0 || team < 0 || canvas <= 0 || !StorageTrackingEnabled(tx) {
		return ErrAssetCheckIncomplete
	}
	if err := lockAssetEditor(tx, user, team); err != nil {
		return err
	}
	var row Canvas
	q := tx.Model(&Canvas{}).Select("canvas.id").Clauses(clause.Locking{Strength: "SHARE"}).
		Joins("LEFT JOIN project p ON p.id=canvas.project_id").
		Where("canvas.id=? AND p.deleted_at IS NULL", canvas)
	if team > 0 {
		q = q.Where("p.team_id=?", team)
	} else {
		q = q.Where("canvas.user_id=? AND (COALESCE(canvas.project_id,0)=0 OR (p.user_id=? AND p.team_id=0))", user, user)
	}
	return wrapNotFound(q.Take(&row).Error)
}

// 仅接收当前事务已确认空间权限且持锁的目标资产。以画布和素材为单位续期。
func HoldLockedDraftAssets(tx *gorm.DB, canvas int, ids []int) error {
	if len(ids) == 0 {
		return nil
	}
	refs := make([]StorageFileRef, 0, len(ids))
	for _, id := range ids {
		if id <= 0 || canvas <= 0 {
			return ErrAssetCheckIncomplete
		}
		refs = append(refs, StorageFileRef{OwnerType: "canvas_draft", OwnerId: canvas,
			Slot: "asset." + strconv.Itoa(id), AssetId: id, RequiresAsset: true})
	}
	return tx.Clauses(clause.OnConflict{DoUpdates: clause.AssignmentColumns([]string{"updated_at"})}).CreateInBatches(&refs, 200).Error
}

func HoldDraftAssets(ctx context.Context, user, team, canvas int, ids []int) ([]int, error) {
	if len(ids) == 0 || len(ids) > 200 {
		return nil, ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	missing := []int{}
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := LockDraftCanvas(tx, user, team, canvas); err != nil {
			return err
		}
		var found []int
		q := inAssetLibrarySpace(tx.Model(&Asset{}), user, team).Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id IN ? AND COALESCE(source_remove_reason,'')<>'expired' AND COALESCE(purpose,'')<>'auxiliary' AND url<>''", ids)
		if err := q.Order("id").Pluck("id", &found).Error; err != nil {
			return err
		}
		valid := make(map[int]bool, len(found))
		for _, id := range found {
			valid[id] = true
		}
		for _, id := range ids {
			if !valid[id] {
				missing = append(missing, id)
			}
		}
		if len(missing) > 0 {
			return nil
		}
		return HoldLockedDraftAssets(tx, canvas, found)
	})
	return missing, err
}
