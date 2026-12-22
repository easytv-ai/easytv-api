package model

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
)

// 绑定用途、历史复核时间和数据库实际删除时间。CONCAT_WS 跳过 NULL，
// 普通加工文件原有的凭证继续有效，不能用于附件或历史复核。
const mediaFingerprint = "SHA2(CONCAT_WS(':','media-v1',id,user_id,team_id,project_id,file_id,COALESCE(cover_file_id,0),size,created_at,recycle_after,NULLIF(purpose,''),media_reviewed_at," +
	"DATE_FORMAT(deleted_at,'%Y%m%d%H%i%s%f'),SHA2(storage_key,256),SHA2(url,256),SHA2(COALESCE(cover_url,''),256)),256)"

const mediaCandidate = "source='media' AND COALESCE(purpose,'') IN ('','auxiliary') AND COALESCE(library_category,'')='' AND import_from=0 AND task_id=0 AND output_key IS NULL AND file_id>0"

// 存量复核只接受没有凭证的软删原件，不重签已失效的凭证，不接管用户回收站。
const historicalCandidate = "deleted_at IS NOT NULL AND media_purge_proof IS NULL AND media_reviewed_at IS NULL AND " + mediaCandidate +
	" AND NOT EXISTS(SELECT 1 FROM storage_change ch WHERE ch.owner_type='asset' AND ch.owner_id=asset.id AND ch.action='trash_30d')"

func unreviewedMedia(tx *gorm.DB, now time.Time) *gorm.DB {
	return tx.Where(historicalCandidate+" AND created_at>0 AND created_at<=? AND deleted_at<=?", now.Unix()-MediaRetentionSeconds, now)
}

func markMediaTrash(tx *gorm.DB, userID, teamID int, ids []int) error {
	return tx.Exec("UPDATE asset SET media_purge_proof="+mediaFingerprint+
		", storage_check=NULL, storage_checked_at=NULL, storage_retry_at=NULL WHERE user_id=? AND team_id=? AND id IN ? AND deleted_at IS NOT NULL AND "+mediaCandidate+" AND media_reviewed_at IS NULL", userID, teamID, ids).Error
}

func expiredMedia(tx *gorm.DB, now time.Time) *gorm.DB {
	cutoff := now.Add(-time.Duration(CurrentRetentionPolicy().GraceDays) * 24 * time.Hour)
	return tx.Where("deleted_at<=? AND media_purge_proof IS NOT NULL AND "+mediaCandidate+
		" AND (media_reviewed_at IS NULL OR media_reviewed_at<=?) AND media_purge_proof="+mediaFingerprint, cutoff, cutoff.Unix())
}

func mediaPurgeEligible(a Asset, now time.Time) bool {
	if !a.DeletedAt.Valid || a.DeletedAt.Time.After(now.Add(-trashRetention)) || a.MediaPurgeProof == "" {
		return false
	}
	if a.MediaReviewedAt != 0 {
		return a.MediaReviewedAt > 0 && a.MediaReviewedAt <= now.Add(-trashRetention).Unix() && validMediaOrigin(a, a.MediaReviewedAt, true)
	}
	return validMediaOrigin(a, a.DeletedAt.Time.Unix(), false)
}

func validMediaOrigin(a Asset, checkedAt int64, historical bool) bool {
	if !a.DeletedAt.Valid || a.CreatedAt > a.DeletedAt.Time.Unix() || a.DeletedAt.Time.Unix() > checkedAt ||
		a.TaskId != 0 || a.OutputKey != nil || a.CoverFileId < 0 {
		return false
	}
	// 旧版没有起算字段，只在内存中校验最短存续时间，绝不改写原始删除日期。
	if historical && a.RecycleAfter == 0 {
		a.RecycleAfter = a.CreatedAt + MediaRetentionSeconds
	}
	a.DeletedAt = gorm.DeletedAt{}
	return a.dueForRecycle(checkedAt, true)
}

func registerHistoricalMedia(tx *gorm.DB, a Asset, files []StorageFile, now time.Time) error {
	if len(files) == 0 {
		return ErrAssetCheckIncomplete
	}
	for _, f := range files {
		keep, err := purgeReferencesExcept(tx, f, []int{a.Id}, a.Id)
		if err != nil {
			return err
		}
		if !keep {
			keep, err = mediaFileUsage(tx, f, a.Id, true)
		}
		if err != nil {
			return err
		}
		if keep {
			return errMediaReferenced
		}
	}
	// 同一事务中先写入复核时间，再按实际落库值生成凭证。此阶段不移除任何记录。
	res := tx.Exec("UPDATE asset SET media_reviewed_at=? WHERE id=? AND "+historicalCandidate, now.Unix(), a.Id)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return ErrAssetCheckIncomplete
	}
	res = tx.Exec("UPDATE asset SET media_purge_proof="+mediaFingerprint+", storage_check=NULL, storage_checked_at=NULL, storage_retry_at=NULL WHERE id=? AND media_reviewed_at=? AND media_purge_proof IS NULL", a.Id, now.Unix())
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return ErrAssetCheckIncomplete
	}
	return nil
}

var errMediaReferenced = errors.New("加工文件仍在使用")

// 每个候选单独提交，任一文件有共享或历史引用时，整条资产及绑定一起回滚。
func PurgeExpiredMedia(ctx context.Context, after int, canRemove func(StorageFile) bool) (int, error) {
	return scanMediaTrash(ctx, after, purgeMedia, canRemove)
}

// ReviewHistoricalMedia 仅登记通过核验的历史记录，之后还需完整等待一个保护期。
func ReviewHistoricalMedia(ctx context.Context, after int, canRemove func(StorageFile) bool) (int, error) {
	return scanMediaTrash(ctx, after, reviewMedia, canRemove)
}

func scanMediaTrash(ctx context.Context, after int, mode purgeMode, canRemove func(StorageFile) bool) (int, error) {
	if !StorageTrackingEnabled(DB) {
		return after, ErrPurgePaused
	}
	return scanMediaPage(ctx, DB.WithContext(ctx).Unscoped(), after, mode, canRemove)
}

func scanMediaPage(ctx context.Context, q *gorm.DB, after int, mode purgeMode, canRemove func(StorageFile) bool) (int, error) {
	if !StorageTrackingEnabled(DB) || canRemove == nil {
		return after, ErrPurgePaused
	}
	const limit = 8
	var rows []Asset
	q = q.Where("id>?", after)
	if mode == reviewMedia {
		q = unreviewedMedia(q, time.Now())
	} else {
		q = expiredMedia(q, time.Now())
	}
	if err := q.Select("id,user_id,team_id,file_id,cover_file_id,deleted_at,media_purge_proof,storage_checked_at").Order("id").Limit(limit).Find(&rows).Error; err != nil {
		return after, err
	}
	var failure error
	for _, a := range rows {
		if ctx.Err() != nil {
			return after, ctx.Err()
		}
		logCheck := func(reason string) {
			if err := recordStorageCheck(ctx, a, reason); err != nil {
				failure = err
			}
		}
		allow := canRemove
		if mode == purgeMedia {
			// 源站读取不能持有用户或资产行锁。事务内只接受本次核验的同一份文件登记。
			var files []StorageFile
			if err := DB.WithContext(ctx).Where("id IN ?", []int{a.FileId, a.CoverFileId}).Find(&files).Error; err != nil {
				failure = err
				logCheck("database")
				after = a.Id
				continue
			}
			verified := map[int]StorageFile{}
			for _, f := range files {
				if f.State == FileReady && validPurgeFile(f) && canRemove(f) {
					verified[f.Id] = f
				}
			}
			if verified[a.FileId].Id == 0 || (a.CoverFileId > 0 && verified[a.CoverFileId].Id == 0) {
				if verified[a.FileId].Id == 0 {
					logCheck("original_recheck")
				} else {
					logCheck("cover_recheck")
				}
				after = a.Id
				continue
			}
			allow = func(current StorageFile) bool {
				f, ok := verified[current.Id]
				return ok && f == current
			}
		}
		out, err := purgeAssets(ctx, a.UserId, a.TeamId, []int{a.Id}, mode, allow)
		switch {
		case err != nil:
			logCheck(storageReason(err, "database"))
		case len(out.Protected) > 0:
			logCheck("referenced")
		case len(out.Unresolved) > 0:
			logCheck("binding_conflict")
		}
		if err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, errMediaReferenced) {
			failure = err
		}
		after = a.Id
	}
	if len(rows) < limit {
		after = 0
	}
	return after, failure
}
