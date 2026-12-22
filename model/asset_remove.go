package model

import (
	"context"
	"database/sql"
	"slices"
	"time"

	"easytv-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type AssetRemoval struct {
	Removed        []int `json:"removed"`
	Missing        []int `json:"missing"`
	QueuedIDs      []int `json:"queued_ids"`
	KeptIDs        []int `json:"kept_ids"`
	FilesPaused    bool  `json:"files_paused,omitempty"`
	PendingFileIDs []int `json:"-"`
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

// 旧客户端仅授权移除记录，保留原保护期。
func RemoveAssetRecords(userID, teamID int, scope string, ids []int) (*AssetRemoval, error) {
	return (AssetRemovalRequest{Scope: scope, IDs: ids}).Apply(context.Background(), userID, teamID, nil)
}

type AssetRemovalRequest struct {
	Scope      string `json:"scope"`
	IDs        []int  `json:"ids"`
	PurgeFiles bool   `json:"purge_files"`
	PurgeIDs   []int  `json:"purge_ids"`
	// 仅 PUT 取消收录需要带回原分类，不能由批量移除请求设置。
	PreviousCategory string `json:"-"`
}

func (r AssetRemovalRequest) Valid() bool {
	if !ValidAssetRemovalScope(r.Scope) || len(r.IDs) == 0 || len(r.IDs) > AssetRemovalLimit ||
		len(r.PurgeIDs) > len(r.IDs) || r.PurgeFiles != (r.PurgeIDs != nil) {
		return false
	}
	if r.PreviousCategory != "" && (r.Scope != AssetLibrary || len(r.IDs) != 1 || !ValidLibraryCategory(r.PreviousCategory)) {
		return false
	}
	for i, id := range r.IDs {
		if id <= 0 || slices.Contains(r.IDs[:i], id) {
			return false
		}
	}
	for i, id := range r.PurgeIDs {
		if !slices.Contains(r.IDs, id) || slices.Contains(r.PurgeIDs[:i], id) {
			return false
		}
	}
	return true
}

// 只复核用户确认时已是最后一个入口的普通素材。锁内再次排除仍有其他入口、
// 仍在回收站项目中、用途或绑定不明、以及导入后等待画布保存的素材。
func (r AssetRemovalRequest) fileCandidates(tx *gorm.DB, rows []Asset, now int64) ([]int, error) {
	var candidates []Asset
	check := classifySource
	if r.Scope == AssetLibrary {
		check = classifyLastLibraryEntry
	}
	for _, a := range rows {
		if !slices.Contains(r.PurgeIDs, a.Id) || a.FileId <= 0 || a.Purpose != "" || a.DeletedAt.Valid ||
			(a.RetentionPolicy <= 0 && (a.SourceExpiresAt != 0 || a.RetentionPolicy != 0 && a.RetentionPolicy != legacyAssetWaiting)) {
			continue
		}
		switch a.Source {
		case AssetSourceGenerated, AssetSourceCompose, AssetSourceUpload, AssetSourceImport:
		default:
			continue
		}
		if check == classifyLastLibraryEntry {
			if a.SourceRemovedAt <= 0 || a.LibraryCategory == "" || (a.SourceRemoveReason != "manual" && a.SourceRemoveReason != "project") ||
				(a.Source == AssetSourceImport && a.RecycleAfter > now) {
				continue
			}
		} else if a.LibraryCategory != "" || a.SourceRemovedAt != 0 || a.SourceRemoveReason != "" {
			continue
		}
		candidates = append(candidates, a)
	}
	ids, _, _, err := classifyAssetRows(tx, candidates, true, nil, check)
	return ids, err
}

// 只能接收当前事务已加锁核验并成功移除最后入口的 ID。提交前不接触存储对象。
func (r *AssetRemoval) queueFiles(tx *gorm.DB, userID, teamID int, confirmed []int, canRemove func(StorageFile) bool) error {
	if len(confirmed) == 0 || canRemove == nil {
		return nil
	}
	for _, id := range confirmed {
		if !slices.Contains(r.Removed, id) {
			return ErrAssetCheckIncomplete
		}
	}
	batch := assetPurgeBatch{mode: purgeConfirmedSource, userID: userID, teamID: teamID, ids: confirmed, canRemove: canRemove}
	if err := batch.execute(tx); err != nil {
		return err
	}
	r.PendingFileIDs = batch.result.PendingFileIDs
	r.QueuedIDs = batch.result.OriginalQueued
	return nil
}

// 按资产而非文件计数。一条视频可有封面，共用原件也可能暂时无法回收。
func (r *AssetRemoval) describeRemoval() {
	if r.QueuedIDs == nil {
		r.QueuedIDs = []int{}
	}
	r.KeptIDs = []int{}
	for _, id := range r.Removed {
		if !slices.Contains(r.QueuedIDs, id) {
			r.KeptIDs = append(r.KeptIDs, id)
		}
	}
}

func (r AssetRemovalRequest) Apply(ctx context.Context, userID, teamID int, canRemove func(StorageFile) bool) (*AssetRemoval, error) {
	if userID <= 0 || teamID < 0 || !r.Valid() || (r.PurgeFiles && canRemove == nil) {
		return nil, ErrNotFound
	}
	scope, ids := r.Scope, r.IDs
	result := &AssetRemoval{Removed: []int{}, Missing: []int{}}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockAssetEditor(tx, userID, teamID); err != nil {
			return err
		}
		q := tx.Model(&Asset{}).Where("user_id = ? AND team_id = ?", userID, teamID)
		if scope == AssetLibrary {
			q = q.Where("library_category <> '' AND COALESCE(purpose,'') <> 'auxiliary'")
		} else {
			q = assetSourceRows(q, scope)
		}
		q = q.Where("NOT " + inTrashProject).Session(&gorm.Session{})
		var found []Asset
		locked := q.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id IN ?", ids).Order("id")
		if !r.PurgeFiles && r.PreviousCategory == "" {
			locked = locked.Select("id")
		}
		if err := locked.Find(&found).Error; err != nil {
			return err
		}
		if r.PreviousCategory != "" {
			if len(found) != 1 || found[0].LibraryCategory != r.PreviousCategory {
				return ErrLibraryChanged
			}
			if found[0].SourceRemoveReason == "expired" || found[0].Url == "" || !IsValidAssetType(found[0].Type) {
				return ErrNotFound
			}
		}
		eligible := make(map[int]bool, len(found))
		for _, a := range found {
			eligible[a.Id] = true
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
		confirmed, err := r.fileCandidates(tx, found, now)
		if err != nil {
			return err
		}
		fields := unlistLibraryFields(now)
		if scope != AssetLibrary {
			fields = map[string]any{
				"source_removed_at":    now,
				"source_remove_reason": "manual",
				// 只有通过本次完整归属、文件和引用核验的老记录才纳入正式版本。
				// 尚有引用的老记录继续走到期时的独立核验，不能仅凭 file_id 取得授权。
				"retention_policy": gorm.Expr("CASE WHEN retention_policy>0 THEN retention_policy WHEN id IN ? THEN ? WHEN retention_policy=? THEN 0 ELSE retention_policy END", confirmed, CurrentRetentionPolicy().Revision+1, legacyAssetWaiting),
				"recycle_after":    gorm.Expr("GREATEST(COALESCE(recycle_after,0), ?)", now+int64(CurrentRetentionPolicy().GraceDays)*daySeconds),
			}
		}
		update := q.Where("id IN ?", result.Removed).Updates(fields)
		if update.Error != nil {
			return update.Error
		}
		if update.RowsAffected != int64(len(found)) {
			return ErrLibraryChanged
		}
		return result.queueFiles(tx, userID, teamID, confirmed, canRemove)
	}, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	result.describeRemoval()
	return result, nil
}
