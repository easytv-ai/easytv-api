package model

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const MaxStorageRetries = 20

type StorageRetryRequest struct {
	Status     string `json:"status"`
	ID         int    `json:"id"`
	OccurredAt int64  `json:"occurred_at"`
	Reason     string `json:"reason"`
}
type StorageRetryResult struct {
	Queued  int `json:"queued"`
	Skipped int `json:"skipped"`
}

// 未确认来源、已丢失或对象代次变化，不能靠重新点击来消除风险。
func retryableHold(reason string) bool {
	switch reason {
	case "delete_failed", "read_failed", "destination", "timeout", "database", "retry_referenced":
		return true
	}
	return false
}

func (row StorageActivityItem) canRetry() bool {
	if row.RetryAt != 0 || row.OccurredAt <= 0 || row.AssetId <= 0 {
		return false
	}
	switch row.Status {
	case "unverified":
		return row.Reason != "" && row.Reason != "registered" && row.Reason != "referenced"
	case FilePurgeHold:
		return row.FileId > 0 && row.UserId > 0 && (row.Slot == "original" || row.Slot == "cover") && retryableHold(row.Reason)
	}
	return false
}

var ErrStorageRetryInput = errors.New("重试参数无效")

// 只登记意愿，不修改清理状态、引用、时间凭证或现有保护期。条件更新防止重复提交和过期页面重试。
func QueueStorageRetries(ctx context.Context, items []StorageRetryRequest) (StorageRetryResult, error) {
	var result StorageRetryResult
	if !StorageTrackingEnabled(DB) {
		return result, ErrPurgePaused
	}
	if len(items) == 0 || len(items) > MaxStorageRetries {
		return result, ErrStorageRetryInput
	}
	for _, v := range items {
		if v.ID <= 0 || v.OccurredAt <= 0 || len(v.Reason) == 0 || len(v.Reason) > 32 || (v.Status != "unverified" && v.Status != FilePurgeHold) {
			return result, ErrStorageRetryInput
		}
	}
	now := time.Now().Unix()
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		seen := map[StorageRetryRequest]bool{}
		for _, v := range items {
			if seen[v] {
				continue
			}
			seen[v] = true
			var res *gorm.DB
			if v.Status == "unverified" {
				res = tx.Exec("UPDATE asset SET storage_retry_at=? WHERE id=? AND storage_retry_at IS NULL AND storage_checked_at=? AND storage_check=? AND storage_check NOT IN ('registered','referenced','')",
					now, v.ID, v.OccurredAt, v.Reason)
			} else {
				if !retryableHold(v.Reason) {
					continue
				}
				res = tx.Exec("UPDATE storage_file SET storage_retry_at=? WHERE id=? AND storage_retry_at IS NULL AND state='purge_hold' AND updated_at=? AND purge_reason=? "+
					"AND purge_asset_id>0 AND purge_user_id>0 AND purge_slot IN ('original','cover') AND (COALESCE(purge_media_id,0)=0 OR purge_media_id=purge_asset_id)",
					now, v.ID, v.OccurredAt, v.Reason)
			}
			if res.Error != nil {
				return res.Error
			}
			result.Queued += int(res.RowsAffected)
		}
		return nil
	})
	if err != nil {
		return StorageRetryResult{}, err
	}
	result.Skipped = len(items) - result.Queued
	return result, nil
}

// 使用与定时作业相同的查询和事务。每一步只看选中的行，完成或失败会清除该次请求。
func RetryStorageChecks(ctx context.Context, probe HistoryProbe, allowed, confirm func(StorageFile) bool) error {
	if !StorageTrackingEnabled(DB) || probe == nil || allowed == nil || confirm == nil {
		return ErrPurgePaused
	}
	var ids []int
	cutoff := time.Now().Unix()
	if err := DB.WithContext(ctx).Unscoped().Model(&Asset{}).Where("storage_retry_at>0 AND storage_retry_at<=?", cutoff).Order("storage_retry_at,id").Limit(4).Pluck("id", &ids).Error; err != nil || len(ids) == 0 {
		return err
	}
	scope := func() *gorm.DB {
		return DB.WithContext(ctx).Unscoped().Where("id IN ? AND storage_retry_at>0 AND storage_retry_at<=? AND storage_checked_at<=storage_retry_at AND storage_check NOT IN ('registered','referenced','')", ids, cutoff)
	}
	if _, _, _, err := reconcileHistoryPage(ctx, scope(), 0, probe, allowed); err != nil {
		return err
	}
	if _, err := scanMediaPage(ctx, scope(), 0, reviewMedia, allowed); err != nil {
		return err
	}
	if _, err := scanMediaPage(ctx, scope(), 0, purgeMedia, confirm); err != nil {
		return err
	}
	// 已恢复、失去资格或不再满足原始查询的条目只撤销请求。
	return DB.WithContext(ctx).Exec("UPDATE asset SET storage_retry_at=NULL WHERE id IN ? AND storage_retry_at>0 AND storage_retry_at<=?", ids, cutoff).Error
}

func RetryHeldFiles(ctx context.Context, verify func(context.Context, StorageFile) error) error {
	if !StorageTrackingEnabled(DB) || verify == nil {
		return ErrPurgePaused
	}
	var files []StorageFile
	if err := DB.WithContext(ctx).Where("state=? AND storage_retry_at>0", FilePurgeHold).Order("storage_retry_at,id").Limit(4).Find(&files).Error; err != nil {
		return err
	}
	var failure error
	for _, f := range files {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := retryHeldFile(ctx, f, verify); err != nil {
			failure = err
			// 事务回滚后仍需明确结束这次尝试，避免重复读取同一批大文件。若提交结果不确定，仅更新原状态、原请求仍匹配的行。
			if ctx.Err() == nil {
				if logErr := DB.WithContext(ctx).Exec("UPDATE storage_file SET storage_retry_at=NULL, purge_reason='database', updated_at=? WHERE id=? AND state=? AND storage_retry_at=? AND updated_at=? AND object_identity=? AND purge_reason=?", time.Now().Unix(), f.Id, FilePurgeHold, f.StorageRetryAt, f.UpdatedAt, f.ObjectIdentity, f.PurgeReason).Error; logErr != nil {
					return logErr
				}
			}
		}
	}
	return failure
}

// 只接受已有清理事务留下的单一原件/封面绑定。重试不会重新登记或覆盖对象身份。
func retryProvenance(f StorageFile) bool {
	return f.StorageRetryAt > 0 && validPurgeReceipt(f)
}

func validPurgeReceipt(f StorageFile) bool {
	return f.UpdatedAt > 0 && f.PurgeAssetId > 0 && f.PurgeUserId > 0 && f.PurgeTeamId >= 0 &&
		(f.PurgeSlot == "original" || f.PurgeSlot == "cover") && (f.PurgeMediaId == 0 || f.PurgeMediaId == f.PurgeAssetId) && validPurgeFile(f)
}

func retiredBinding(tx *gorm.DB, f StorageFile) (bool, error) {
	var n int64
	err := tx.Model(&StorageFileRef{}).Where("owner_type='asset' AND owner_id=? AND slot=? AND file_id=? AND url_hash=? AND active=0", f.PurgeAssetId, f.PurgeSlot, f.Id, f.URLHash).Count(&n).Error
	return n == 1, err
}

func retryHeldFile(ctx context.Context, snapshot StorageFile, verify func(context.Context, StorageFile) error) error {
	if snapshot.State != FilePurgeHold || snapshot.StorageRetryAt <= 0 {
		return nil
	}
	reason := ""
	if snapshot.UpdatedAt > snapshot.StorageRetryAt || !retryProvenance(snapshot) || !retryableHold(snapshot.PurgeReason) {
		reason = "invalid_file"
	} else if err := verify(ctx, snapshot); err != nil {
		if errors.Is(err, ErrPurgePaused) {
			return nil
		}
		reason = storageReason(err, "read_failed")
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var f StorageFile
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=? AND state=? AND storage_retry_at=?", snapshot.Id, FilePurgeHold, snapshot.StorageRetryAt).Take(&f).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if f != snapshot {
			reason = "object_changed"
		}
		if reason == "" {
			ok, err := retiredBinding(tx, f)
			if err != nil {
				return err
			}
			if !ok {
				reason = "binding_conflict"
			}
		}
		if reason == "" {
			used, err := pendingFileUsage(tx, f)
			if err != nil {
				return err
			}
			if used {
				reason = "retry_referenced"
			}
		}
		if reason != "" {
			f.PurgeReason = reason
			return changePurgeState(tx, f, FilePurgeHold)
		}
		// 不调用存储删除。提交后交给普通持久清理队列，再次加锁并核验。
		return changePurgeState(tx, f, FilePurgePending)
	})
}
