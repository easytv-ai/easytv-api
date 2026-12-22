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

// 只复核原项目已清理的旧来源。之前可能受项目画布或历史版本保护；
// 收录或被其他内容使用的素材维持原状，后续巡检再次核验。
func EnrollRetiredProjectSources(ctx context.Context, after int) (int, error) {
	return enrollLegacyPage(ctx, func(tx *gorm.DB, policy RetentionPolicy) (int, error) {
		const size = 50
		var rows []Asset
		q := legacyAssetRows(tx).Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id>? AND project_id=0 AND origin_project_id>0 AND COALESCE(source_expires_at,0)=0 AND COALESCE(library_category,'')=''", after).
			Where("NOT EXISTS (SELECT 1 FROM project p WHERE p.id=asset.origin_project_id)").Order("id").Limit(size)
		if err := q.Find(&rows).Error; err != nil {
			return after, err
		}
		next := 0
		if len(rows) == size {
			next = rows[len(rows)-1].Id
		}
		ids, _, _, err := classifyLegacyAssets(tx, rows, true)
		if err != nil || len(ids) == 0 {
			return next, err
		}
		now := common.GetTimestamp()
		var registered int64
		for _, source := range []string{AssetSourceGenerated, AssetSourceUpload, AssetSourceImport, AssetSourceCompose} {
			r := legacyAssetRows(tx).Where("id IN ? AND source=? AND COALESCE(source_expires_at,0)=0", ids, source).
				UpdateColumns(map[string]any{"retention_policy": policy.Revision + 1, "source_expires_at": now + int64(policy.sourceDays(source))*daySeconds})
			if r.Error != nil {
				return next, r.Error
			}
			registered += r.RowsAffected
		}
		if registered != int64(len(ids)) {
			return next, ErrRetentionConflict
		}
		return next, nil
	})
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
