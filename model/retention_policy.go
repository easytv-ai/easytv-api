package model

import (
	"errors"
	"sync/atomic"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const daySeconds int64 = 86400

var ErrRetentionConflict = errors.New("清理规则已更新，请刷新后重试")
var ErrRetentionInvalid = errors.New("保留期限或巡检间隔无效")

// Append-only revisions keep the actor and the effective time of each policy.
// A shorter period applies to new sources, never backdates existing deadlines.
type RetentionPolicy struct {
	Revision      int64 `json:"revision" gorm:"primaryKey;autoIncrement:false"`
	GeneratedDays int   `json:"generated_days"`
	UploadDays    int   `json:"upload_days"`
	ComposeDays   int   `json:"compose_days"`
	ProjectDays   int   `json:"project_days"`
	MediaDays     int   `json:"media_days"`
	GraceDays     int   `json:"grace_days"`
	NoticeDays    int   `json:"notice_days"`
	ScanMinutes   int   `json:"scan_minutes"`
	Enabled       bool  `json:"enabled"`
	AutoAfter     int64 `json:"-" gorm:"default:0"`
	ActorID       int   `json:"actor_id"`
	CreatedAt     int64 `json:"created_at"`
}

func (RetentionPolicy) TableName() string { return "asset_retention_policy" }

func DefaultRetentionPolicy() RetentionPolicy {
	return RetentionPolicy{GeneratedDays: 30, UploadDays: 90, ComposeDays: 90, ProjectDays: 30, MediaDays: 7, GraceDays: 30, NoticeDays: 7, ScanMinutes: 60}
}

// A paused policy may accumulate overdue sources. Always allow the notice
// window after activation before running the first automatic sweep.
func (p RetentionPolicy) AutomaticDue(now int64) bool {
	return p.Enabled && p.AutoAfter <= now
}

// 自动任务持有当前策略的共享锁直到提交。保存新版本时必须先锁定同一行。
// 不能使用巡检开始时的缓存继续执行已经停用或已经延长保护期的规则。
func checkSweepPolicy(tx *gorm.DB, expected RetentionPolicy) error {
	current, err := readPolicy(tx.Clauses(clause.Locking{Strength: "SHARE"}))
	if err != nil {
		return err
	}
	if current.Revision != expected.Revision {
		return ErrRetentionConflict
	}
	if !current.AutomaticDue(time.Now().Unix()) {
		return ErrPurgePaused
	}
	return nil
}

func (p RetentionPolicy) valid() bool {
	for _, n := range []int{p.GeneratedDays, p.UploadDays, p.ComposeDays, p.ProjectDays, p.MediaDays, p.GraceDays} {
		if n < 1 || n > 3650 {
			return false
		}
	}
	return p.MediaDays >= 7 && p.GraceDays >= 30 && p.NoticeDays >= 1 && p.NoticeDays <= 30 && p.ScanMinutes >= 5 && p.ScanMinutes <= 1440
}

var currentRetention atomic.Pointer[RetentionPolicy]

func CurrentRetentionPolicy() RetentionPolicy {
	if p := currentRetention.Load(); p != nil {
		return *p
	}
	return DefaultRetentionPolicy()
}

func readPolicy(db *gorm.DB) (RetentionPolicy, error) {
	var p RetentionPolicy
	result := db.Order("revision DESC").Limit(1).Find(&p)
	if result.Error != nil {
		return p, result.Error
	}
	if result.RowsAffected == 0 {
		return DefaultRetentionPolicy(), nil
	}
	if !p.valid() {
		return p, ErrRetentionInvalid
	}
	return p, nil
}

func ReadRetentionPolicy() (RetentionPolicy, error) {
	p, err := readPolicy(DB)
	if err == nil {
		cacheRetention(p)
	}
	return p, err
}

func cacheRetention(p RetentionPolicy) {
	for {
		old := currentRetention.Load()
		if old != nil && old.Revision > p.Revision {
			return
		}
		if currentRetention.CompareAndSwap(old, &p) {
			return
		}
	}
}

func SaveRetentionPolicy(p RetentionPolicy, actor int) (RetentionPolicy, error) {
	if actor <= 0 || !p.valid() {
		return p, ErrRetentionInvalid
	}
	err := DB.Transaction(func(tx *gorm.DB) error {
		prior, err := readPolicy(tx.Clauses(clause.Locking{Strength: "UPDATE"}))
		if err != nil {
			return err
		}
		if prior.Revision != p.Revision {
			return ErrRetentionConflict
		}
		p.Revision++
		p.ActorID = actor
		p.CreatedAt = time.Now().Unix()
		p.AutoAfter = prior.AutoAfter
		if !p.Enabled {
			p.AutoAfter = 0
		} else if !prior.Enabled {
			p.AutoAfter = p.CreatedAt + int64(p.NoticeDays)*daySeconds
		}
		if err := tx.Create(&p).Error; err != nil {
			return err
		}
		if p.Enabled && !prior.Enabled {
			if err := activateLegacyProjects(tx, p); err != nil {
				return err
			}
			return activateLegacyAssets(tx, p)
		}
		return nil
	})
	if err == nil {
		cacheRetention(p)
	}
	return p, err
}

func (p RetentionPolicy) sourceDays(source string) int {
	switch source {
	case AssetSourceGenerated:
		return p.GeneratedDays
	case AssetSourceUpload, AssetSourceImport:
		return p.UploadDays
	case AssetSourceCompose:
		return p.ComposeDays
	}
	return 0
}

func (p RetentionPolicy) initialize(a *Asset) {
	a.OriginProjectId = a.ProjectId
	if a.Source == AssetSourceMedia && a.ImportFrom == 0 && a.LibraryCategory == "" {
		a.RecycleAfter = a.CreatedAt + int64(p.MediaDays)*daySeconds
	}
	days := p.sourceDays(a.Source)
	if days == 0 || a.Purpose != "" {
		return
	}
	a.RetentionPolicy = int(p.Revision) + 1
	a.SourceExpiresAt = a.CreatedAt + int64(days)*daySeconds
}
