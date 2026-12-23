package model

import (
	"context"
	"database/sql"

	"easytv-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 每次核对一页。游标跨过仍受保护的行，扫到末尾再从头复查。
// 补登记只设置未来期限，不执行清理，提醒期内也可以给旧项目完整的恢复期。
func EnrollLegacyTrash(ctx context.Context, after int) (int, error) {
	return enrollLegacyPage(ctx, func(tx *gorm.DB, policy RetentionPolicy) (int, error) {
		var rows []Project
		q := legacyProjectRows(tx).Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id>? AND COALESCE(trash_expires_at,0)=0", after).Order("id").Limit(legacyProjectPage)
		if err := q.Find(&rows).Error; err != nil {
			return after, err
		}
		next := 0
		if len(rows) == legacyProjectPage {
			next = rows[len(rows)-1].Id
		}
		ids, _, _, err := classifyLegacyProjects(tx, rows, true)
		if err != nil || len(ids) == 0 {
			return next, err
		}
		r := legacyProjectRows(tx).Where("id IN ? AND COALESCE(trash_expires_at,0)=0", ids).
			UpdateColumns(projectEnrollmentFields(policy, common.GetTimestamp()))
		if r.Error != nil {
			return next, r.Error
		}
		if r.RowsAffected != int64(len(ids)) {
			return next, ErrRetentionConflict
		}
		return next, nil
	})
}

const retiredProjectOrigin = "origin_project_id>0 AND NOT EXISTS (SELECT 1 FROM project p WHERE p.id=asset.origin_project_id)"

// 保留原项目已彻删的范围。无来源项目的旧记录还需有取消收录或正式解绑的证据，
// 不能仅因当前无人使用就追溯计时。登记前仍核验文件、项目和全部剩余引用。
func EnrollLegacySources(ctx context.Context, after int) (int, error) {
	return enrollLegacyPage(ctx, func(tx *gorm.DB, policy RetentionPolicy) (int, error) {
		scope := unregisteredSourceRows(tx).Where("(" + retiredProjectOrigin + ") OR " +
			"(COALESCE(origin_project_id,0)=0 AND (last_unreferenced_at>0 OR " +
			"EXISTS (SELECT 1 FROM storage_file_ref r WHERE r.updated_at>0 AND " + lifecycleReleasedRef + ")))")
		page, err := retiredSourcePage(tx, scope, policy, after, true)
		return page.Next, err
	})
}

func unregisteredSourceRows(tx *gorm.DB) *gorm.DB {
	return legacyAssetRows(tx).
		Where("project_id=0 AND COALESCE(source_expires_at,0)=0 AND COALESCE(library_category,'')=''")
}

func retiredSourceRows(tx *gorm.DB) *gorm.DB {
	return unregisteredSourceRows(tx).Where(retiredProjectOrigin)
}

const retiredPageSize = 50

type RetiredSourceReport struct {
	Revision                             int64
	Next, Scanned, Protected, Unresolved int
	Eligible                             []int
}

// 候选查询限定在本次操作的范围内。复核和写入使用同一事务，不回溯创建日期。
func retiredSourcePage(tx, scope *gorm.DB, policy RetentionPolicy, after int, apply bool) (RetiredSourceReport, error) {
	report := RetiredSourceReport{Revision: policy.Revision}
	var rows []Asset
	// 保留原始范围用于更新，分页、排序和锁只作用于查询。
	q := projectRows(scope.Session(&gorm.Session{}), apply).Where("id>?", after).Order("id").Limit(retiredPageSize)
	if err := q.Find(&rows).Error; err != nil {
		return report, err
	}
	report.Scanned = len(rows)
	if len(rows) == retiredPageSize {
		report.Next = rows[len(rows)-1].Id
	}
	var err error
	report.Eligible, report.Protected, report.Unresolved, err = classifyLegacyAssets(tx, rows, apply)
	if err != nil || !apply || len(report.Eligible) == 0 {
		return report, err
	}
	now := common.GetTimestamp()
	r := scope.Where("id IN ?", report.Eligible).UpdateColumns(map[string]any{
		"retention_policy": policy.Revision + 1,
		"source_expires_at": gorm.Expr("CASE source WHEN 'generated' THEN ? WHEN 'compose' THEN ? ELSE ? END",
			now+int64(policy.GeneratedDays)*daySeconds, now+int64(policy.ComposeDays)*daySeconds, now+int64(policy.UploadDays)*daySeconds),
	})
	if r.Error != nil {
		return report, r.Error
	}
	if r.RowsAffected != int64(len(report.Eligible)) {
		return report, ErrRetentionConflict
	}
	return report, nil
}

// 手动补登记限于指定作者、空间和预览过的编号。只设置期限，不启动后台清理。
func BackfillRetiredSources(db *gorm.DB, user, team, after int, revision int64, ids []int) (RetiredSourceReport, error) {
	return backfillSources(db, user, team, after, revision, ids, retiredSourceRows)
}

// 手动核验允许选择从未使用过的无项目记录，不要求曾经解绑。
func BackfillUnassignedSources(db *gorm.DB, user, team, after int, revision int64, ids []int) (RetiredSourceReport, error) {
	return backfillSources(db, user, team, after, revision, ids, func(tx *gorm.DB) *gorm.DB {
		return unregisteredSourceRows(tx).Where("COALESCE(origin_project_id,0)=0")
	})
}

func backfillSources(db *gorm.DB, user, team, after int, revision int64, ids []int, candidates func(*gorm.DB) *gorm.DB) (RetiredSourceReport, error) {
	var report RetiredSourceReport
	apply := len(ids) > 0
	if user <= 0 || team < 0 || after < 0 || len(ids) > retiredPageSize || apply != (revision > 0) ||
		!StorageTrackingEnabled(db) || db.Statement.SkipHooks || db.SkipDefaultTransaction || db.DryRun {
		return report, ErrAssetCheckIncomplete
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		q := tx
		if apply {
			q = tx.Clauses(clause.Locking{Strength: "SHARE"})
		}
		policy, err := readPolicy(q)
		if err != nil {
			return err
		}
		if !policy.Enabled || policy.Revision <= 0 {
			return ErrPurgePaused
		}
		scope := candidates(tx).Where("user_id=? AND team_id=?", user, team)
		if apply {
			if policy.Revision != revision {
				return ErrRetentionConflict
			}
			scope = scope.Where("id IN ?", ids)
		}
		report, err = retiredSourcePage(tx, scope, policy, after, apply)
		return err
	}, &sql.TxOptions{ReadOnly: !apply, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return RetiredSourceReport{}, err
	}
	return report, nil
}

func enrollLegacyPage(ctx context.Context, page func(*gorm.DB, RetentionPolicy) (int, error)) (int, error) {
	if projectCleanupPaused() {
		return 0, ErrPurgePaused
	}
	if !StorageTrackingEnabled(DB) || DB.Statement.SkipHooks || DB.SkipDefaultTransaction || DB.DryRun {
		return 0, ErrAssetCheckIncomplete
	}
	var next int
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		policy, err := readPolicy(tx.Clauses(clause.Locking{Strength: "SHARE"}))
		if err != nil {
			return err
		}
		if !policy.Enabled || policy.Revision <= 0 || projectCleanupPaused() {
			return ErrPurgePaused
		}
		next, err = page(tx, policy)
		return err
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	return next, err
}
