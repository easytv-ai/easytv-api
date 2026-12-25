package service

import (
	"context"
	"strings"
	"time"

	"easytv-api/common"
	"easytv-api/model"
	"gorm.io/gorm"
)

// 和资产、预占同事务提交。ETag 只用于锁定对象版本，绝不写入 SHA-256 字段。
func finishVideoFile(tx *gorm.DB, id int, url, etag string, size int64) error {
	if err := model.FinishStorageFile(tx, id, url, "", size, true); err != nil {
		return err
	}
	res := tx.Model(&model.StorageFile{}).Where("id = ?", id).Updates(map[string]any{
		"video_etag": etag, "video_check_at": time.Now().Unix(), "video_check_tag": common.WorkerTag(),
	})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return errStorageCheck
	}
	return nil
}

func pendingVideoMatches(s *OSSStorage, key string, f *model.StorageFile) bool {
	if f.Checksum != "" || f.VideoETag == "" || f.VideoCheckAt <= 0 || f.Size <= 0 || f.VideoCheckTag != common.WorkerTag() {
		return false
	}
	size, etag, exists, err := s.HeadObject(key)
	return err == nil && exists && size == f.Size && etag == f.VideoETag
}

// 每个 API 进程串行处理。进程中断后租约自然到期，其它实例可以继续领取。
func ServeVideoChecks(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
		s, err := videoOSSStore()
		if err != nil || !model.StorageTrackingEnabled(model.DB) {
			continue
		}
		if err := checkNextVideo(ctx, model.DB, s); err != nil {
			common.SysError("视频完整性校验未完成，后台将重试")
		}
	}
}

func checkNextVideo(ctx context.Context, db *gorm.DB, s *OSSStorage) error {
	now := time.Now().Unix()
	var f model.StorageFile
	lookup := db.Where("video_check_at <= ? AND video_check_tag = ? AND state = ? AND provider = ? AND instance = ? AND bucket = ?", now, common.WorkerTag(), model.FileReady, "oss", s.Endpoint, s.Bucket).
		Order("video_check_at ASC, id ASC").Limit(1).Find(&f)
	if lookup.Error != nil || lookup.RowsAffected == 0 {
		return lookup.Error
	}
	lease := now + 12*60
	guarded := func(due int64) *gorm.DB {
		return db.Model(&model.StorageFile{}).Where("id = ? AND video_check_at = ? AND video_etag = ? AND state = ? AND checksum = ''", f.Id, due, f.VideoETag, model.FileReady)
	}
	claim := guarded(f.VideoCheckAt).Update("video_check_at", lease)
	if claim.Error != nil || claim.RowsAffected != 1 {
		return claim.Error
	}
	key := strings.TrimPrefix(f.StorageKey, s.objectKey(""))
	target, err := storageTarget(s, key)
	if err != nil || !isSafeKey(key) || target.ObjectIdentity != f.ObjectIdentity || s.objectKey(key) != f.StorageKey {
		return errStorageCheck
	}
	check, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	digest, err := videoChecksum(check, s, key, f.Size, f.VideoETag)
	if err != nil {
		return err
	}
	return guarded(lease).Updates(map[string]any{"checksum": digest, "video_check_at": nil, "video_check_tag": nil, "video_etag": nil}).Error
}
