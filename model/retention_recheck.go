package model

import (
	"context"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"time"
)

// A source may have been removed long before its last saved usage. Re-read
// retired binding timestamps under the asset and file locks before purging.
func recheckSourceRetention(tx *gorm.DB, rows []Asset, now int64, protected map[int]bool) error {
	var ids []int
	for _, a := range rows {
		if a.RetentionPolicy > 0 {
			ids = append(ids, a.Id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	p, err := readPolicy(tx)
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
	for _, a := range rows {
		if a.RetentionPolicy <= 0 {
			continue
		}
		flag, ok := flags[a.Id]
		if !ok || flag.Used || (!p.Enabled && a.SourceRemoveReason == "expired") ||
			max(a.SourceRemovedAt, flag.Released, a.LastUnreferencedAt)+int64(p.GraceDays)*daySeconds > now {
			protected[a.Id] = true
		}
	}
	return nil
}

// Revisit single-object cleanup receipts only. Never sweep arbitrary unbound
// files or legacy path-only queue entries. The consumer verifies content again.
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
			var files []StorageFile
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where(where, cutoff).Where("id=?", id).Find(&files).Error; err != nil {
				return err
			}
			if len(files) != 1 {
				return nil
			}
			f := files[0]
			if !validPurgeFile(f) || !allowed(f) {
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
