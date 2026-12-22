package model

import (
	"easytv-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type AssetRemoval struct {
	Removed []int `json:"removed"`
	Missing []int `json:"missing"`
}

const AssetRemovalLimit = 100

// HoldRemovedSources 导入返回与画布保存之间尚未建立新引用。调用方已完成空间校验并锁定这些行。
// 只延后清理，不重新展示上传或生成历史。
func HoldRemovedSources(tx *gorm.DB, ids []int) error {
	if len(ids) == 0 {
		return nil
	}
	return tx.Model(&Asset{}).Where("id IN ? AND source_removed_at > 0", ids).
		Update("recycle_after", gorm.Expr("GREATEST(COALESCE(recycle_after,0), ?)", common.GetTimestamp()+int64(CurrentRetentionPolicy().GraceDays)*daySeconds)).Error
}

func ValidAssetRemovalScope(scope string) bool {
	return scope == AssetLibrary || scope == AssetSourceGenerated || scope == AssetSourceUpload
}

// 取消收录不会改变生成/上传记录。若来源已移除，从最后一次取消收录重新计保护期。
// 已登记的加工文件沿用自己的期限，旧文件不据此获得回收资格。
func unlistLibraryFields(now int64) map[string]any {
	return map[string]any{
		"library_category":     "",
		"last_unreferenced_at": now,
		"source_expires_at":    gorm.Expr("CASE WHEN retention_policy>0 AND source_removed_at IS NULL THEN GREATEST(COALESCE(source_expires_at,0),?) ELSE source_expires_at END", now+int64(CurrentRetentionPolicy().GraceDays)*daySeconds),
		"recycle_after": gorm.Expr(`CASE
 WHEN source_removed_at > 0 THEN GREATEST(COALESCE(recycle_after,0), ?)
 WHEN source = 'media' AND recycle_after > 0 THEN ?
 ELSE recycle_after END`, now+int64(CurrentRetentionPolicy().GraceDays)*daySeconds, now+int64(CurrentRetentionPolicy().MediaDays)*daySeconds),
	}
}

// RemoveAssetRecords 只改变指定列表的成员关系。资产、文件和依赖仍然有效，
// 不需要在交互请求内扫描历史画布。按 ID 排序加锁，与收录、引用写入和过期检查互斥。
func RemoveAssetRecords(userID, teamID int, scope string, ids []int) (*AssetRemoval, error) {
	if userID <= 0 || teamID < 0 || !ValidAssetRemovalScope(scope) || len(ids) == 0 || len(ids) > AssetRemovalLimit {
		return nil, ErrNotFound
	}
	result := &AssetRemoval{Removed: []int{}, Missing: []int{}}
	err := DB.Transaction(func(tx *gorm.DB) error {
		if err := lockAssetEditor(tx, userID, teamID); err != nil {
			return err
		}
		q := tx.Model(&Asset{}).Where("user_id = ? AND team_id = ?", userID, teamID)
		if scope == AssetLibrary {
			q = q.Where("library_category <> '' AND COALESCE(purpose,'') <> 'auxiliary'")
		} else {
			q = assetSourceRows(q, scope)
		}
		q = q.Session(&gorm.Session{})
		var found []int
		if err := q.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id IN ?", ids).Order("id").Pluck("id", &found).Error; err != nil {
			return err
		}
		eligible := make(map[int]bool, len(found))
		for _, id := range found {
			eligible[id] = true
		}
		for _, id := range ids {
			if eligible[id] {
				result.Removed = append(result.Removed, id)
			} else {
				result.Missing = append(result.Missing, id)
			}
		}
		if len(found) == 0 {
			return nil
		}
		now := common.GetTimestamp()
		fields := unlistLibraryFields(now)
		if scope != AssetLibrary {
			fields = map[string]any{
				"source_removed_at":    now,
				"source_remove_reason": "manual",
				"retention_policy":     gorm.Expr("CASE WHEN retention_policy=? THEN 0 ELSE retention_policy END", legacyAssetWaiting),
				"recycle_after":        gorm.Expr("GREATEST(COALESCE(recycle_after,0), ?)", now+int64(CurrentRetentionPolicy().GraceDays)*daySeconds),
			}
		}
		update := q.Where("id IN ?", found).Updates(fields)
		if update.Error != nil {
			return update.Error
		}
		if update.RowsAffected != int64(len(found)) {
			return ErrLibraryChanged
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}
