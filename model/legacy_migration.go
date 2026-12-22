package model

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"easytv-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Zero is untouched legacy data. Positive versions are already enrolled.
// Waiting rows have no deadline and never satisfy lifecycleCandidates.
const (
	legacyAssetWaiting = -1
	legacyAssetPage    = 100
	legacyProjectPage  = 10
	legacyAuditAction  = "asset.legacy_migration"
)

var (
	ErrLegacyPage    = errors.New("请先完成历史数据试算，再确认当前批次")
	ErrLegacyChanged = errors.New("数据、引用或保留规则有变化，请重新试算本批次")
	ErrLegacyEnabled = errors.New("自动清理开启期间仅支持试算")
	ErrLegacyEmpty   = errors.New("本批次没有可纳入的记录")
)

type LegacyCursor struct {
	AfterAsset   int `json:"after_asset"`
	AfterProject int `json:"after_project"`
}

type LegacyReport struct {
	LegacyCursor
	Revision           string `json:"revision"`
	Scanned            int    `json:"scanned"`
	EligibleGenerated  int    `json:"eligible_generated"`
	EligibleUpload     int    `json:"eligible_upload"`
	EligibleCompose    int    `json:"eligible_compose"`
	Protected          int    `json:"protected"`
	Unresolved         int    `json:"unresolved"`
	ProjectsScanned    int    `json:"projects_scanned"`
	EligibleProjects   int    `json:"eligible_projects"`
	ProjectsProtected  int    `json:"projects_protected"`
	ProjectsUnresolved int    `json:"projects_unresolved"`
	NextAsset          int    `json:"next_asset"`
	NextProject        int    `json:"next_project"`
	HasMore            bool   `json:"has_more"`
	ActorID            int    `json:"actor_id"`
	CreatedAt          int64  `json:"created_at"`
}

type LegacyMigrationStatus struct {
	AutoProjectEnrollment bool          `json:"auto_project_enrollment"`
	LegacyProjects        int64         `json:"legacy_projects"`
	Enabled               bool          `json:"enabled"`
	PendingAssets         int64         `json:"pending_assets"`
	PendingProjects       int64         `json:"pending_projects"`
	Last                  *LegacyReport `json:"last,omitempty"`
}

func waitingLegacyAssets(tx *gorm.DB) *gorm.DB {
	return tx.Model(&Asset{}).Where("retention_policy=? AND COALESCE(source_expires_at,0)=0 AND source_removed_at IS NULL", legacyAssetWaiting).
		Where("COALESCE(purpose,'')='' AND source IN ?", []string{AssetSourceGenerated, AssetSourceUpload, AssetSourceImport, AssetSourceCompose})
}

// One consistent snapshot for counts and the latest committed batch. Keep the
// result in the existing operation log; never expose its request metadata.
func ReadLegacyMigration(ctx context.Context, root bool) (LegacyMigrationStatus, error) {
	var status LegacyMigrationStatus
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		p, err := readPolicy(tx)
		if err != nil {
			return err
		}
		status.Enabled = p.Enabled
		status.AutoProjectEnrollment = true
		if err := legacyProjectRows(tx).Count(&status.LegacyProjects).Error; err != nil {
			return err
		}
		if err := waitingLegacyAssets(tx).Count(&status.PendingAssets).Error; err != nil {
			return err
		}
		if err := tx.Unscoped().Model(&Project{}).Where("trash_policy=? AND deleted_at IS NOT NULL AND trash_expires_at=0", legacyProjectWaiting).Count(&status.PendingProjects).Error; err != nil {
			return err
		}
		var last AuditLog
		r := tx.Select("other").Where("action=? AND category=? AND success=1", legacyAuditAction, AuditCategoryOperation).Order("id DESC").Limit(1).Find(&last)
		if r.Error != nil || r.RowsAffected == 0 {
			return r.Error
		}
		if last.Other.Op == nil || last.Other.Op.Params["report"] == nil {
			return ErrAssetCheckIncomplete
		}
		raw, err := common.Marshal(last.Other.Op.Params["report"])
		if err != nil {
			return err
		}
		var report LegacyReport
		if err := common.Unmarshal(raw, &report); err != nil {
			return err
		}
		if !root {
			report.ActorID = 0
		}
		status.Last = &report
		return nil
	}, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	return status, err
}

func PreviewLegacyMigration(ctx context.Context, cursor LegacyCursor) (LegacyReport, error) {
	return legacyMigration(ctx, cursor, "", nil)
}

func ConfirmLegacyMigration(ctx context.Context, cursor LegacyCursor, revision string, actor AuditLog) (LegacyReport, error) {
	if actor.UserId <= 0 || actor.ActorRole != common.RoleRootUser || len(revision) != 64 {
		return LegacyReport{}, ErrLegacyPage
	}
	return legacyMigration(ctx, cursor, revision, &actor)
}

// A cursor of -1 means this side has been exhausted. Blocked rows can remain
// on one page without starving another page or the other kind of record.
func legacyMigration(ctx context.Context, cursor LegacyCursor, revision string, actor *AuditLog) (LegacyReport, error) {
	if cursor.AfterAsset < -1 || cursor.AfterProject < -1 || cursor.AfterAsset == -1 && cursor.AfterProject == -1 {
		return LegacyReport{}, ErrLegacyPage
	}
	if !StorageTrackingEnabled(DB) {
		return LegacyReport{}, ErrAssetCheckIncomplete
	}
	ctx, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	lock := actor != nil
	report := LegacyReport{LegacyCursor: cursor, NextAsset: -1, NextProject: -1}
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Serialize with SaveRetentionPolicy even on the first policy revision.
		locked := func(q *gorm.DB) *gorm.DB {
			if lock {
				return q.Clauses(clause.Locking{Strength: "UPDATE"})
			}
			return q
		}
		p, err := readPolicy(locked(tx))
		if err != nil {
			return err
		}
		if lock && p.Enabled {
			return ErrLegacyEnabled
		}
		var projects []Project
		if cursor.AfterProject >= 0 {
			err = locked(legacyProjectRows(tx)).Where("id>?", cursor.AfterProject).Order("id").Limit(legacyProjectPage + 1).Find(&projects).Error
			if err != nil {
				return err
			}
			if len(projects) > legacyProjectPage {
				projects = projects[:legacyProjectPage]
				report.NextProject = projects[len(projects)-1].Id
			}
		}
		var assets []Asset
		if cursor.AfterAsset >= 0 {
			err = locked(legacyAssetRows(tx)).Where("id>?", cursor.AfterAsset).Order("id").Limit(legacyAssetPage + 1).Find(&assets).Error
			if err != nil {
				return err
			}
			if len(assets) > legacyAssetPage {
				assets = assets[:legacyAssetPage]
				report.NextAsset = assets[len(assets)-1].Id
			}
		}
		// Take both pages' row locks before any regular consistent reads.
		projectIDs, blocked, unknown, err := classifyLegacyProjects(tx, projects, lock)
		if err != nil {
			return err
		}
		report.ProjectsScanned, report.EligibleProjects = len(projects), len(projectIDs)
		report.ProjectsProtected, report.ProjectsUnresolved = blocked, unknown
		report.Scanned = len(assets)
		report.HasMore = report.NextAsset >= 0 || report.NextProject >= 0
		var ids []int
		for i := 0; i < len(assets); i += 50 {
			eligible, protected, unresolved, err := classifyLegacyAssets(tx, assets[i:min(i+50, len(assets))], lock)
			if err != nil {
				return err
			}
			ids = append(ids, eligible...)
			report.Protected += protected
			report.Unresolved += unresolved
		}
		if err := report.summarize(p, assets, projects, ids, projectIDs); err != nil {
			return err
		}
		if !lock {
			return nil
		}
		if report.Revision != revision {
			return ErrLegacyChanged
		}
		if len(ids)+len(projectIDs) == 0 {
			return ErrLegacyEmpty
		}
		if err := stageLegacyProjects(tx, projectIDs); err != nil {
			return err
		}
		if len(ids) > 0 {
			res := legacyAssetRows(tx).Where("id IN ? AND COALESCE(library_category,'')='' AND COALESCE(source_expires_at,0)=0", ids).
				UpdateColumn("retention_policy", legacyAssetWaiting)
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected != int64(len(ids)) {
				return ErrLegacyChanged
			}
		}
		report.ActorID = actor.UserId
		report.CreatedAt = time.Now().Unix()
		// Unlike ordinary asynchronous audit messages this is also the receipt.
		// If recording it fails, roll back both kinds of enrollment.
		actor.EventId = common.NewRequestId()
		actor.Category, actor.Action = AuditCategoryOperation, legacyAuditAction
		actor.Content = "登记历史素材与回收站项目，等待启用保留规则"
		actor.CreatedAt, actor.Success, actor.Status = report.CreatedAt, true, 200
		actor.Other = AuditOther{Op: &AuditOperation{Action: legacyAuditAction, Params: AuditFields{"report": report}}}
		return tx.Create(actor).Error
	}, &sql.TxOptions{ReadOnly: !lock, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return LegacyReport{}, err
	}
	return report, nil
}

// Include exact identities, not just counts. Only the digest is returned.
func (r *LegacyReport) summarize(p RetentionPolicy, assets []Asset, projects []Project, ids, projectIDs []int) error {
	selected := make(map[int]bool, len(ids))
	for _, id := range ids {
		selected[id] = true
	}
	var identity []any
	for _, a := range assets {
		identity = append(identity, []any{a.Id, a.UserId, a.TeamId, a.ProjectId, a.FileId, a.CoverFileId, a.CreatedAt, a.Source, a.LibraryCategory, a.ImportFrom, a.Url, a.CoverUrl, a.StorageKey, a.Size, a.LastUnreferencedAt})
		if !selected[a.Id] {
			continue
		}
		switch a.Source {
		case AssetSourceGenerated:
			r.EligibleGenerated++
		case AssetSourceUpload, AssetSourceImport:
			r.EligibleUpload++
		case AssetSourceCompose:
			r.EligibleCompose++
		default:
			return ErrAssetCheckIncomplete
		}
	}
	if r.Scanned != r.Unresolved+r.Protected+len(ids) || len(ids) != r.EligibleGenerated+r.EligibleUpload+r.EligibleCompose ||
		r.ProjectsScanned != r.ProjectsProtected+r.ProjectsUnresolved+r.EligibleProjects {
		return ErrAssetCheckIncomplete
	}
	for _, pr := range projects {
		identity = append(identity, []any{pr.Id, pr.UserId, pr.TeamId, pr.DeletedAt.Time.UnixMicro(), pr.TrashBatch, pr.TrashPolicy, pr.TrashExpiresAt})
	}
	raw, err := common.Marshal([]any{p.Revision, r, identity, ids, projectIDs})
	if err != nil {
		return err
	}
	r.Revision = digest(string(raw))
	return nil
}

// Run only on the disabled -> enabled transition, in the policy transaction.
// Never date an old source from its creation, nor shorten an existing deadline.
// Collection, reference and trash protections continue to apply at every scan.
func activateLegacyAssets(tx *gorm.DB, p RetentionPolicy) error {
	if !p.Enabled || p.CreatedAt <= 0 || p.Revision <= 0 || !p.valid() {
		return ErrRetentionInvalid
	}
	for _, source := range []string{AssetSourceGenerated, AssetSourceUpload, AssetSourceImport, AssetSourceCompose} {
		deadline := p.CreatedAt + int64(p.sourceDays(source))*daySeconds
		err := waitingLegacyAssets(tx).Where("source=?", source).UpdateColumns(map[string]any{
			"retention_policy":  p.Revision + 1,
			"source_expires_at": deadline,
		}).Error
		if err != nil {
			return err
		}
	}
	return nil
}
