package model

import (
	"context"
	"slices"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func removedSourceDeadline(a Asset, released int64, p RetentionPolicy) int64 {
	return max(a.RecycleAfter, max(a.SourceRemovedAt, released, a.LastUnreferencedAt)+int64(p.GraceDays)*daySeconds)
}

// A source may have been removed long before its last saved usage. Re-read
// retired binding timestamps under the asset and file locks before purging.
func recheckSourceRetention(tx *gorm.DB, rows []Asset, now int64, protected map[int]bool) error {
	var ids []int
	for _, a := range rows {
		ids = append(ids, a.Id)
	}
	if len(ids) == 0 {
		return nil
	}
	p, err := readPolicy(tx.Clauses(clause.Locking{Strength: "SHARE"}))
	if err != nil {
		return err
	}
	if p.Revision != CurrentRetentionPolicy().Revision {
		return ErrRetentionConflict
	}
	flags, err := lifecycleState(tx, ids)
	if err != nil {
		return err
	}
	var legacy []int
	for _, a := range rows {
		flag, ok := flags[a.Id]
		// 已主动移除的旧来源同样需要复核最后解绑时间。自动过期则还须等重新启用提醒期结束。
		if !ok || flag.Used || (a.SourceRemoveReason == "expired" && (!p.AutomaticDue(now) || flag.ProjectRetained)) ||
			removedSourceDeadline(a, flag.Released, p) > now {
			protected[a.Id] = true
		} else if a.RetentionPolicy <= 0 && !protected[a.Id] {
			legacy = append(legacy, a.Id)
		}
	}
	// 旧手动移除可能早于文件补登记。补登记不等于取得清理权限，
	// 必须再核对当前用户、空间、项目、引入授权和旧版期限字段。
	if len(legacy) > 0 {
		var verified []int
		if err := tx.Model(&Asset{}).Where("id IN ? AND source_remove_reason='manual' AND COALESCE(retention_policy,0) IN (0,?) AND COALESCE(source_expires_at,0)=0", legacy, legacyAssetWaiting).
			Where(legacyScopeSQL).Pluck("id", &verified).Error; err != nil {
			return err
		}
		for _, id := range legacy {
			if !slices.Contains(verified, id) {
				protected[id] = true
			}
		}
	}
	return nil
}

// 仅复核有精确退役凭证的文件。实际消费仍会核验当前对象和引用。
func RecheckRetainedFiles(ctx context.Context, after int, p RetentionPolicy, allowed func(StorageFile) bool) (int, error) {
	if !p.AutomaticDue(time.Now().Unix()) || !StorageTrackingEnabled(DB) || allowed == nil {
		return after, ErrPurgePaused
	}
	cutoff := time.Now().Unix() - int64(p.GraceDays)*daySeconds
	var ids []int
	const where = "state='ready' AND purge_reason='referenced' AND purge_asset_id>0 AND purge_user_id>0 AND purge_slot IN ('original','cover') AND updated_at<=?"
	if err := DB.WithContext(ctx).Model(&StorageFile{}).Where(where, cutoff).Where("id>?", after).Order("id").Limit(32).Pluck("id", &ids).Error; err != nil {
		return after, err
	}
	for _, id := range ids {
		err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := checkSweepPolicy(tx, p); err != nil {
				return err
			}
			var files []StorageFile
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where(where, cutoff).Where("id=?", id).Find(&files).Error; err != nil {
				return err
			}
			if len(files) != 1 {
				return nil
			}
			f := files[0]
			if !validPurgeReceipt(f) || !allowed(f) {
				return nil
			}
			if f.StorageRetryAt != 0 {
				return nil
			}
			ok, err := retiredBinding(tx, f)
			if err != nil || !ok {
				return err
			}
			used, err := purgeReferences(tx, f, []int{f.PurgeAssetId})
			if err != nil || used {
				return err
			}
			var recent int64
			if err := tx.Model(&StorageFileRef{}).Where("(file_id=? OR asset_id=? OR url_hash=?) AND updated_at>?", id, f.PurgeAssetId, f.URLHash, cutoff).Count(&recent).Error; err != nil || recent > 0 {
				return err
			}
			if used, err = legacyFileUsage(tx, f.StorageKey); err != nil || used {
				return err
			}
			return changePurgeState(tx, f, FilePurgePending)
		})
		if err != nil {
			return id, err
		}
	}
	if len(ids) < 32 {
		return 0, nil
	}
	return ids[len(ids)-1], nil
}
