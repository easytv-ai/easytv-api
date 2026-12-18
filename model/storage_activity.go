package model

import (
	"context"
	"errors"
	"io/fs"
	"time"

	"easytv-api/common"
	"gorm.io/gorm"
)

// 原始错误可能包含签名地址或本地路径。只持久化内部定义的原因码。
type storageProblem string

func (p storageProblem) Error() string { return string(p) }

const (
	CheckPath        storageProblem = "invalid_path"
	CheckSize        storageProblem = "size_mismatch"
	CheckTime        storageProblem = "time_mismatch"
	CheckCover       storageProblem = "invalid_cover"
	CheckDestination storageProblem = "destination"
	CheckChanged     storageProblem = "object_changed"
	CheckVersion     storageProblem = "object_version"
	CheckMissing     storageProblem = "object_missing"
	CheckRead        storageProblem = "read_failed"
	CheckScope       storageProblem = "owner_scope"
	CheckSnapshot    storageProblem = "asset_changed"
	CheckBinding     storageProblem = "binding_conflict"
	CheckConflict    storageProblem = "file_conflict"
	CheckAmbiguous   storageProblem = "multiple_files"
)

func storageReason(err error, fallback string) string {
	var problem storageProblem
	switch {
	case errors.As(err, &problem):
		return string(problem)
	case errors.Is(err, fs.ErrNotExist):
		return string(CheckMissing)
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "timeout"
	case errors.Is(err, gorm.ErrRecordNotFound), errors.Is(err, ErrNotFound):
		return string(CheckScope)
	case errors.Is(err, errMediaReferenced):
		return "referenced"
	case errors.Is(err, ErrAssetCheckIncomplete):
		return "incomplete"
	}
	return fallback
}

// 最近一次复核按资产覆盖，避免反复巡检同一失败项导致日志无限增长。
// 只有当前版本仍匹配时才可更新，不参与删除授权。
func recordStorageCheck(ctx context.Context, a Asset, reason string) error {
	// 源站读取超时后，仍允许用独立的短时限写入原因。
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	return DB.WithContext(ctx).Exec("UPDATE asset SET storage_check=?,storage_checked_at=?,storage_retry_at=NULL WHERE id=? AND user_id=? AND team_id=? "+
		"AND COALESCE(file_id,0)=? AND COALESCE(cover_file_id,0)=? AND deleted_at <=> ? AND COALESCE(media_purge_proof,'')=? AND COALESCE(storage_checked_at,0)=?",
		reason, time.Now().Unix(), a.Id, a.UserId, a.TeamId, a.FileId, a.CoverFileId, a.DeletedAt, a.MediaPurgeProof, a.StorageCheckedAt).Error
}

type StorageActivityItem struct {
	Status      string `json:"status"`
	Reason      string `json:"reason"`
	AssetId     int    `json:"asset_id"`
	FileId      int    `json:"file_id"`
	UserId      int    `json:"user_id"`
	TeamId      int    `json:"team_id"`
	Slot        string `json:"slot"`
	Provider    string `json:"provider"`
	Size        int64  `json:"size"`
	OccurredAt  int64  `json:"occurred_at"`
	ReviewAfter int64  `json:"review_after"`
	RetryAt     int64  `json:"retry_at"`
	Retryable   bool   `json:"retryable"`
}
type StorageActivityReport struct {
	RetryEnabled  bool                  `json:"retry_enabled"`
	Counts        map[string]int64      `json:"counts"`
	ReleasedBytes int64                 `json:"released_bytes"`
	Total         int64                 `json:"total"`
	Items         []StorageActivityItem `json:"items"`
}

var activityStates = []string{"registered", "unverified", "waiting", "protected", "purge_pending", "purge_hold", "purged"}

// 文件行是释放字节数的唯一来源。按文件计数，不关联一对多引用或变更日志。
// 资产行展示最近一次核验结果，保护期截止不承诺届时一定删除。
const activityRows = `SELECT IF(f.state='ready','protected',f.state) AS status,
 COALESCE(NULLIF(f.purge_reason,''),IF(f.state='purged','removed',IF(f.state='purge_pending','queued','unknown'))) AS reason,
 COALESCE(f.purge_asset_id,f.purge_media_id,0) AS asset_id, f.id AS file_id,
 COALESCE(f.purge_user_id,0) AS user_id,COALESCE(f.purge_team_id,0) AS team_id,
 COALESCE(f.purge_slot,'') AS slot,f.provider,f.size,f.updated_at AS occurred_at,0 AS review_after, COALESCE(f.storage_retry_at,0) AS retry_at
 FROM storage_file f WHERE f.state IN ('purged','purge_pending','purge_hold') OR (f.state='ready' AND f.purge_reason='referenced')
 UNION ALL
 SELECT CASE WHEN a.storage_check='registered' THEN 'registered' WHEN a.storage_check='referenced' THEN 'protected'
 WHEN a.storage_check IS NOT NULL THEN 'unverified' ELSE 'waiting' END,
 COALESCE(a.storage_check,'grace'),a.id,COALESCE(a.file_id,0),a.user_id,a.team_id,'',COALESCE(f.provider,''),a.size,
 COALESCE(a.storage_checked_at,a.media_reviewed_at,FLOOR(UNIX_TIMESTAMP(a.deleted_at))),
 IF(a.deleted_at IS NOT NULL AND a.media_purge_proof IS NOT NULL,COALESCE(a.media_reviewed_at,FLOOR(UNIX_TIMESTAMP(a.deleted_at)))+?,0),COALESCE(a.storage_retry_at,0)
 FROM asset a LEFT JOIN storage_file f ON f.id=a.file_id
 WHERE a.storage_checked_at IS NOT NULL OR (a.deleted_at IS NOT NULL AND a.media_purge_proof IS NOT NULL)`

func StorageActivity(ctx context.Context, page *common.PageInfo, status string, id, userID int) (StorageActivityReport, error) {
	result := StorageActivityReport{Counts: map[string]int64{}, Items: []StorageActivityItem{}}
	for _, key := range activityStates {
		result.Counts[key] = 0
	}
	if _, ok := result.Counts[status]; status != "" && !ok || id < 0 || userID < 0 {
		return result, errors.New("invalid filter")
	}
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		q := func() *gorm.DB {
			query := tx.Table("("+activityRows+") AS activity", int64(trashRetention/time.Second))
			if id > 0 {
				query = query.Where("asset_id=? OR file_id=?", id, id)
			}
			if userID > 0 {
				query = query.Where("user_id=?", userID)
			}
			return query
		}
		var totals []struct {
			Status            string
			Records, Released int64
		}
		if err := q().Select("status, COUNT(*) AS records, COALESCE(SUM(IF(status='purged',size,0)),0) AS released").Group("status").Scan(&totals).Error; err != nil {
			return err
		}
		for _, s := range totals {
			result.Counts[s.Status] = s.Records
			if s.Status == FilePurged {
				result.ReleasedBytes = s.Released
			}
			if status == "" || status == s.Status {
				result.Total += s.Records
			}
		}
		if result.Total == 0 {
			return nil
		}
		rows := q()
		if status != "" {
			rows = rows.Where("status=?", status)
		}
		if err := rows.Order("occurred_at DESC,status,asset_id DESC,file_id DESC").Limit(page.GetPageSize()).Offset(page.GetStartIdx()).Scan(&result.Items).Error; err != nil {
			return err
		}
		for i := range result.Items {
			result.Items[i].Retryable = result.Items[i].canRetry()
		}
		return nil
	})
	return result, err
}
