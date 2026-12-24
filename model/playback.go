package model

import (
	"encoding/json"
	"errors"
	"fmt"

	"easytv-api/common"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	// 包括多档清单和分片校验。处理步骤应留出写回状态的时间。
	PlaybackLeaseSeconds = 600

	PlaybackQueued     = "queued"
	PlaybackProcessing = "processing"
	PlaybackReady      = "ready"
	PlaybackFailed     = "failed"
)

var ErrPlaybackPending = errors.New("视频仍在处理或转码失败，暂时无法发布")

func (w *Work) PlaybackPublishable() bool {
	return w.PlaybackStatus == "" || w.PlaybackStatus == PlaybackReady
}

// 保留数据库中的原片地址供快照比对。所有作品入口（包括活动嵌套作品）
// 只向旧播放器提供兼容 MP4，未就绪时不把原片当作兜底。
func (w Work) PlaybackVideoURL() string {
	if w.PlaybackStatus == "" {
		return w.VideoUrl
	}
	if w.PlaybackStatus == PlaybackReady {
		return w.PreviewUrl
	}
	return ""
}

// 编辑表单可能回传公开的预览地址。只允许原样回传，不从客户端更新成片。
func (w Work) MatchesPlaybackSource(assetID *int, url *string) bool {
	return (assetID == nil || *assetID == w.AssetId) &&
		(url == nil || *url == w.VideoUrl || *url == w.PlaybackVideoURL())
}

func (w Work) MarshalJSON() ([]byte, error) {
	type workJSON Work
	w.VideoUrl = w.PlaybackVideoURL()
	return json.Marshal(workJSON(w))
}

type PlaybackProfile uint8

const (
	PlaybackFourTiers PlaybackProfile = iota
	PlaybackTwoTiersV1
	PlaybackFiveTiersV2
)

// PlaybackJob 是同一空间、同一不可变原件的一套派生文件。原片仍由作品快照跟踪。
// 每次领取都增加 Lease，失去租约的请求无法写回。重试时递增 Attempt，隔离旧目录。
type PlaybackJob struct {
	// 由当前原件身份复核得到，恢复旧任务时保持首次提交的输出规格和幂等令牌。
	Profile PlaybackProfile `gorm:"-" json:"-"`
	v1Key   string
	v2Key   string

	PlaybackKey string `gorm:"type:char(64);primaryKey"`
	WorkerTag   string `gorm:"type:varchar(32);index:idx_playback_due,priority:1"`
	Status      string `gorm:"type:varchar(16);index:idx_playback_due,priority:2"`
	NextAt      int64  `gorm:"index:idx_playback_due,priority:3"`
	Lease       int64
	UserId      int
	TeamId      int
	AssetId     int
	FileId      int
	InputKey    string `gorm:"type:varchar(500)"`
	SourceUrl   string `gorm:"type:varchar(1000)"`
	Width       int
	Height      int
	Duration    float64
	Attempt     int
	Failures    int
	StartedAt   int64
	ParentJobId string `gorm:"type:varchar(128)"`
	LastError   string `gorm:"type:varchar(100)"`
	PreviewUrl  string `gorm:"type:varchar(1000)"`
	HLSUrl      string `gorm:"column:hls_url;type:varchar(1000)"`
	Inventory   string `gorm:"type:longtext"`
	CreatedAt   int64
	UpdatedAt   int64
}

func (PlaybackJob) TableName() string { return "playback_job" }

func NewPlaybackJob(a *Asset, identity string) *PlaybackJob {
	tag := common.WorkerTag()
	source := fmt.Sprintf("%s\x00%d/%d/%d/%d\x00%s\x00%s", tag, a.UserId, a.TeamId, a.Id, a.FileId, identity, a.Url)
	return &PlaybackJob{PlaybackKey: digest("ims-v3\x00" + source),
		v1Key: digest("ims-v1\x00" + source), v2Key: digest("ims-v2\x00" + source),
		WorkerTag: tag, Status: PlaybackQueued, Attempt: 1,
		UserId: a.UserId, TeamId: a.TeamId, AssetId: a.Id, FileId: a.FileId, InputKey: a.StorageKey, SourceUrl: a.Url,
		Width: a.Width, Height: a.Height, Duration: a.Duration, NextAt: common.GetTimestamp()}
}

// ProfileForKey 仅用于恢复或重试已存在的任务。新发布始终按当前规格去重。
func (j *PlaybackJob) ProfileForKey(key string) (PlaybackProfile, bool) {
	switch key {
	case "":
		return 0, false
	case j.PlaybackKey:
		return PlaybackFourTiers, true
	case j.v1Key:
		return PlaybackTwoTiersV1, true
	case j.v2Key:
		return PlaybackFiveTiersV2, true
	default:
		return 0, false
	}
}

func (j *PlaybackJob) MatchesPlaybackKey(key string) bool {
	_, ok := j.ProfileForKey(key)
	return ok
}

// BindPlayback 与首次创建作品和冻结快照在同一个事务内。并发投稿共享同一条任务。
func BindPlayback(tx *gorm.DB, w *Work, job *PlaybackJob) error {
	if job == nil {
		return nil
	}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(job).Error; err != nil {
		return err
	}
	var current PlaybackJob
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("playback_key = ?", job.PlaybackKey).First(&current).Error; err != nil {
		return err
	}
	if current.UserId != w.UserId || current.AssetId != w.AssetId || current.SourceUrl != w.VideoUrl {
		return ErrNotFound
	}
	w.PlaybackKey, w.PlaybackStatus = current.PlaybackKey, current.Status
	if current.Status == PlaybackReady {
		if current.PreviewUrl == "" || current.HLSUrl == "" {
			return ErrPlaybackPending
		}
		w.PreviewUrl, w.HLSUrl = current.PreviewUrl, current.HLSUrl
		if w.Duration <= 0 {
			w.Duration = current.Duration
		}
	} else {
		w.Status, w.PublishedAt = WorkStatusDraft, 0
	}
	return nil
}

func playbackWorks(tx *gorm.DB, j *PlaybackJob) *gorm.DB {
	return tx.Model(&Work{}).Where("playback_key = ? AND user_id = ? AND asset_id = ? AND video_url = ?", j.PlaybackKey, j.UserId, j.AssetId, j.SourceUrl)
}

// ClaimPlayback 不持锁等待云端。崩溃后其他进程可用相同的 ClientToken 或已有任务 ID 继续。
func ClaimPlayback() (*PlaybackJob, error) {
	var j PlaybackJob
	now := common.GetTimestamp()
	err := DB.Transaction(func(tx *gorm.DB) error {
		result := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("worker_tag = ? AND status IN ? AND next_at <= ?", common.WorkerTag(), []string{PlaybackQueued, PlaybackProcessing}, now).
			Order("next_at, playback_key").Limit(1).Find(&j)
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		if j.Status == PlaybackQueued {
			if err := playbackWorks(tx, &j).Where("playback_status = ?", PlaybackQueued).Update("playback_status", PlaybackProcessing).Error; err != nil {
				return err
			}
			j.StartedAt = now
		}
		j.Lease++
		j.NextAt, j.Status = now+PlaybackLeaseSeconds, PlaybackProcessing
		return tx.Model(&j).Updates(map[string]any{"status": j.Status, "next_at": j.NextAt, "lease": j.Lease, "started_at": j.StartedAt}).Error
	})
	if err != nil || j.PlaybackKey == "" {
		return nil, err
	}
	return &j, nil
}

func PlaybackRequested(j *PlaybackJob) (bool, error) {
	var n int64
	err := playbackWorks(DB, j).Where("playback_status = ? AND status = ? AND review_status <> ?", PlaybackProcessing, WorkStatusDraft, WorkReviewRejected).Count(&n).Error
	return n > 0, err
}

func playbackMayPublish(w *Work) bool {
	return w.Status == WorkStatusDraft && w.ReviewStatus != WorkReviewRejected && !w.DeletedAt.Valid &&
		w.SnapshotId > 0 && w.PublishedAt == 0 && w.PlaybackStatus == PlaybackProcessing
}

// SavePlayback 只有成功提交后才返回需要发送首次发布通知的作品。
func SavePlayback(j *PlaybackJob) ([]*Work, error) {
	var published []*Work
	err := DB.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&PlaybackJob{}).Where("playback_key = ? AND status = ? AND lease = ?", j.PlaybackKey, PlaybackProcessing, j.Lease).
			Updates(map[string]any{"status": j.Status, "next_at": j.NextAt, "parent_job_id": j.ParentJobId,
				"last_error": j.LastError, "failures": j.Failures, "preview_url": j.PreviewUrl, "hls_url": j.HLSUrl, "inventory": j.Inventory,
				"width": j.Width, "height": j.Height, "duration": j.Duration, "lease": j.Lease + 1})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrNotFound
		}
		if j.Status == PlaybackProcessing {
			return nil
		}
		if j.Status != PlaybackReady && j.Status != PlaybackFailed {
			return ErrPlaybackPending
		}
		if j.Status == PlaybackReady && (j.PreviewUrl == "" || j.HLSUrl == "") {
			return ErrPlaybackPending
		}
		var works []*Work
		if err := playbackWorks(tx, j).Where("playback_status = ?", PlaybackProcessing).Clauses(clause.Locking{Strength: "UPDATE"}).Find(&works).Error; err != nil {
			return err
		}
		now := common.GetTimestamp()
		for _, w := range works {
			fields := map[string]any{"playback_status": j.Status, "updated_at": now}
			if j.Status == PlaybackReady {
				fields["preview_url"], fields["hls_url"] = j.PreviewUrl, j.HLSUrl
				w.PreviewUrl, w.HLSUrl = j.PreviewUrl, j.HLSUrl
				if w.Duration <= 0 && j.Duration > 0 {
					fields["duration"] = j.Duration
					w.Duration = j.Duration
				}
				if playbackMayPublish(w) {
					fields["status"], fields["published_at"] = WorkStatusPublished, now
					w.Status, w.PublishedAt = WorkStatusPublished, now
					published = append(published, w)
				}
			}
			w.PlaybackStatus = j.Status
			if err := updateOne(tx.Model(&Work{}).Where("id = ?", w.Id), fields); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return published, nil
}

func RetryPlayback(w *Work) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		var j PlaybackJob
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("worker_tag = ? AND playback_key = ? AND user_id = ? AND status = ?", common.WorkerTag(), w.PlaybackKey, w.UserId, PlaybackFailed).First(&j).Error
		if err != nil {
			return wrapNotFound(err)
		}
		if err := playbackWorks(tx, &j).Where("id = ? AND status = ? AND review_status <> ? AND playback_status = ?", w.Id, WorkStatusDraft, WorkReviewRejected, PlaybackFailed).Clauses(clause.Locking{Strength: "UPDATE"}).First(w).Error; err != nil {
			return wrapNotFound(err)
		}
		fields := map[string]any{"status": PlaybackQueued, "next_at": common.GetTimestamp(), "started_at": 0,
			"failures": 0, "last_error": ""}
		// 临时读写失败时沿用父任务与幂等令牌，避免为同一份转码再次付费。
		if j.LastError != "transient" {
			fields["parent_job_id"], fields["attempt"] = "", j.Attempt+1
		}
		if err := tx.Model(&j).Updates(fields).Error; err != nil {
			return err
		}
		w.PlaybackStatus = PlaybackQueued
		return playbackWorks(tx, &j).Where("playback_status = ?", PlaybackFailed).Update("playback_status", PlaybackQueued).Error
	})
}
