package model

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"time"

	"easytv-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 手动清理按当前来源规则判断闲置，不依赖自动过期开关或历史登记的到期时间。
type cleanupWindow struct {
	policy RetentionPolicy
	now    int64
}

func (w cleanupWindow) cutoff(source string) int64 {
	return w.now - int64(w.policy.sourceDays(source))*daySeconds
}

type AssetCleanupFilters []string

func (filters AssetCleanupFilters) Valid() bool {
	if len(filters) == 0 || len(filters) > 4 {
		return false
	}
	for i, filter := range filters {
		switch filter {
		case "unassigned", "archived", "unused", "unused_project":
		default:
			return false
		}
		if slices.Contains(filters[:i], filter) {
			return false
		}
	}
	return true
}

type AssetCleanupItem struct {
	ProjectId         int      `json:"project_id"`
	OriginProjectName string   `json:"origin_project_name,omitempty"`
	ProjectState      string   `json:"project_state"`
	Id                int      `json:"id"`
	Name              string   `json:"name"`
	Type              string   `json:"type"`
	Url               string   `json:"url,omitempty"`
	CoverUrl          string   `json:"cover_url,omitempty"`
	Source            string   `json:"source"`
	Size              int64    `json:"size"`
	CreatedAt         int64    `json:"created_at"`
	Filters           []string `json:"filters"`
}

type AssetCleanupPreview struct {
	Items           []AssetCleanupItem `json:"items"`
	NextBeforeID    int                `json:"next_before_id"`
	RetentionPolicy struct {
		GeneratedDays int `json:"generated_days"`
		UploadDays    int `json:"upload_days"`
		ComposeDays   int `json:"compose_days"`
	} `json:"retention_policy"`
}

// 生成、合成、上传和引入共享一个游标。项目在回收站时，即使来源显示在
// 未关联列表中也不参与清理，保留完整恢复的机会。
func (filters AssetCleanupFilters) candidates(tx *gorm.DB, userID, teamID int, window cleanupWindow) *gorm.DB {
	q := tx.Model(&Asset{}).Where("user_id=? AND team_id=?", userID, teamID).
		Where("source IN ? AND source_removed_at IS NULL AND COALESCE(source_remove_reason,'')=''", []string{AssetSourceGenerated, AssetSourceCompose, AssetSourceUpload, AssetSourceImport}).
		Where("file_id>0 AND COALESCE(library_category,'')='' AND COALESCE(purpose,'')=''").
		Where("(retention_policy>0 OR (COALESCE(retention_policy,0) IN (0,?) AND COALESCE(source_expires_at,0)=0))", legacyAssetWaiting).
		Where("NOT " + inTrashProject)
	var conditions []string
	var args []any
	if slices.Contains(filters, "unassigned") {
		conditions = append(conditions, "(COALESCE(project_id,0)=0 AND NOT "+projectRetainsSource+")")
	} else if slices.Contains(filters, "archived") {
		conditions = append(conditions, "(COALESCE(project_id,0)=0 AND origin_project_id>0 AND NOT "+projectRetainsSource+")")
	}
	for _, key := range []string{"unused", "unused_project"} {
		if !slices.Contains(filters, key) {
			continue
		}
		// 按主键最多命中一个项目。标量子查询避免 MariaDB 将含来源回溯的
		// EXISTS 重写成不支持的行值 IN，预览与确认沿用相同归属条件。
		project := "(" + sourceProjectQuery + ") IS NOT NULL"
		if key == "unused" {
			project = "COALESCE(project_id,0)=0 AND NOT " + projectRetainsSource
		}
		conditions = append(conditions, "(created_at>0 AND GREATEST(created_at,COALESCE(last_unreferenced_at,0))<="+
			"CASE source WHEN 'generated' THEN ? WHEN 'compose' THEN ? ELSE ? END AND "+project+")")
		args = append(args, window.cutoff(AssetSourceGenerated), window.cutoff(AssetSourceCompose), window.cutoff(AssetSourceUpload))
	}
	return q.Where("("+strings.Join(conditions, " OR ")+")", args...)
}

// 仅在资产和文件通过引用核验后计算分组。发现阶段的创建时间不能单独证明
// 已达到闲置期限，还需核对最后解绑及取消收录时间。一个来源只返回一次。
func (filters AssetCleanupFilters) matches(a Asset, flag lifecycleFlags, cutoff int64) []string {
	var tags []string
	if a.ProjectId == 0 && !flag.ProjectRetained {
		tags = append(tags, "unassigned")
		if a.OriginProjectId > 0 {
			tags = append(tags, "archived")
		}
	}
	if a.CreatedAt > 0 && max(a.CreatedAt, a.LastUnreferencedAt, flag.Released) <= cutoff {
		if flag.ProjectRetained {
			tags = append(tags, "unused_project")
		} else if a.ProjectId == 0 {
			tags = append(tags, "unused")
		}
	}
	for _, tag := range tags {
		if slices.Contains(filters, tag) {
			return tags
		}
	}
	return nil
}

func (filters AssetCleanupFilters) check(tx *gorm.DB, rows []Asset, window cleanupWindow, lock bool) ([]AssetCleanupItem, error) {
	ids, _, _, err := classifySourceRows(tx, rows, lock, nil)
	if err != nil {
		return nil, err
	}
	flags, err := lifecycleState(tx, ids)
	if err != nil {
		return nil, err
	}
	items := make([]AssetCleanupItem, 0, len(ids))
	for _, a := range rows {
		flag, ok := flags[a.Id]
		if !ok || flag.Used {
			continue
		}
		if tags := filters.matches(a, flag, window.cutoff(a.Source)); len(tags) != 0 {
			item := AssetCleanupItem{
				Id: a.Id, Name: a.Name, Type: a.Type, Source: a.Source, Size: a.Size, CreatedAt: a.CreatedAt, Filters: tags,
				ProjectState: "unassigned",
			}
			if a.Type == AssetTypeImage || a.Type == AssetTypeVideo {
				item.Url, item.CoverUrl = a.Url, a.CoverUrl
			}
			if flag.ProjectRetained {
				item.ProjectState, item.ProjectId, item.OriginProjectName = "active", flag.ProjectId, flag.ProjectName
			} else if a.OriginProjectId > 0 {
				item.ProjectState, item.OriginProjectName = "archived", a.OriginProjectName
			}
			items = append(items, item)
		}
	}
	return items, nil
}

func PreviewAssetCleanup(ctx context.Context, userID, teamID int, filters AssetCleanupFilters, beforeID int) (AssetCleanupPreview, error) {
	var result AssetCleanupPreview
	if userID <= 0 || teamID < 0 || !filters.Valid() || beforeID < 0 {
		return result, ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		policy, err := readPolicy(tx)
		if err != nil {
			return err
		}
		result.RetentionPolicy.GeneratedDays = policy.GeneratedDays
		result.RetentionPolicy.UploadDays = policy.UploadDays
		result.RetentionPolicy.ComposeDays = policy.ComposeDays
		window := cleanupWindow{policy: policy, now: common.GetTimestamp()}
		q := filters.candidates(tx, userID, teamID, window)
		if beforeID > 0 {
			q = q.Where("id<?", beforeID)
		}
		var rows []Asset
		if err := q.Order("id DESC").Limit(AssetRemovalLimit + 1).Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) > AssetRemovalLimit {
			rows = rows[:AssetRemovalLimit]
			// 即使这一页全部受保护，也按已检查的最后一行继续。
			result.NextBeforeID = rows[len(rows)-1].Id
		}
		items, err := filters.check(tx, rows, window, false)
		result.Items = items
		return err
	}, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	return result, err
}

// 仅接受用户逐项选定的 ID。在成员、资产及文件锁内复核来源，变化项与无权
// 访问项统一列入 missing。旧客户端未确认清理原件，仍保留原保护期。
func ConfirmAssetCleanup(ctx context.Context, userID, teamID int, filters AssetCleanupFilters, ids []int) (*AssetRemoval, error) {
	return ConfirmAssetCleanupWithFiles(ctx, userID, teamID, filters, ids, nil)
}

func ConfirmAssetCleanupWithFiles(ctx context.Context, userID, teamID int, filters AssetCleanupFilters, ids []int, canRemove func(StorageFile) bool) (*AssetRemoval, error) {
	if userID <= 0 || teamID < 0 || !filters.Valid() || len(ids) == 0 || len(ids) > AssetRemovalLimit {
		return nil, ErrNotFound
	}
	for i, id := range ids {
		if id <= 0 || slices.Contains(ids[:i], id) {
			return nil, ErrNotFound
		}
	}
	result := &AssetRemoval{Removed: []int{}, Missing: []int{}}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockAssetEditor(tx, userID, teamID); err != nil {
			return err
		}
		policy, err := readPolicy(tx.Clauses(clause.Locking{Strength: "SHARE"}))
		if err != nil {
			return err
		}
		now := common.GetTimestamp()
		window := cleanupWindow{policy: policy, now: now}
		q := filters.candidates(tx, userID, teamID, window).Session(&gorm.Session{})
		var rows []Asset
		if err := q.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id IN ?", ids).Order("id").Find(&rows).Error; err != nil {
			return err
		}
		items, err := filters.check(tx, rows, window, true)
		if err != nil {
			return err
		}
		eligible := make(map[int]bool, len(items))
		for _, item := range items {
			eligible[item.Id] = true
		}
		for _, id := range ids {
			if eligible[id] {
				result.Removed = append(result.Removed, id)
			} else {
				result.Missing = append(result.Missing, id)
			}
		}
		if len(result.Removed) == 0 {
			return nil
		}
		update := q.Where("id IN ? AND NOT "+lifecycleUsed, result.Removed).Updates(map[string]any{
			"source_removed_at":    now,
			"source_remove_reason": "manual",
			"retention_policy":     gorm.Expr("CASE WHEN retention_policy>0 THEN retention_policy ELSE ? END", policy.Revision+1),
			"recycle_after":        gorm.Expr("GREATEST(COALESCE(recycle_after,0), ?)", now+int64(policy.GraceDays)*daySeconds),
		})
		if update.Error != nil {
			return update.Error
		}
		if update.RowsAffected != int64(len(result.Removed)) {
			return ErrAssetCheckIncomplete
		}
		return result.queueFiles(tx, userID, teamID, result.Removed, canRemove)
	}, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	result.describeRemoval()
	return result, nil
}
