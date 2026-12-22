package model

import (
	"gorm.io/gorm"
	"time"
)

// A result pointer on a terminal job is not a separate user decision to keep
// the output. In-flight jobs, inputs and unknown bindings remain protective.
const lifecycleRef = `r.owner_type <> 'asset' AND NOT (
 (r.owner_type='generation_task' AND r.slot='result' AND EXISTS(SELECT 1 FROM generation_task t WHERE t.id=r.owner_id AND t.status='succeeded' AND t.result_asset_id=asset.id AND t.user_id=asset.user_id AND (t.team_id=asset.team_id OR ` + movedGenerationResult + `)))
 OR (r.owner_type='compose_job' AND (r.slot='output' OR r.slot LIKE 'output.%') AND EXISTS(SELECT 1 FROM compose_job j WHERE j.id=r.owner_id AND j.status=2 AND j.user_id=asset.user_id AND (j.team_id=asset.team_id OR ` + movedComposeResult + `)))
 OR (r.owner_type='media_job' AND (r.slot='output' OR r.slot LIKE 'output.%') AND EXISTS(SELECT 1 FROM media_job m WHERE m.id=r.owner_id AND m.status=2 AND m.user_id=asset.user_id AND m.team_id=asset.team_id)))`
const lifecycleMatch = `(r.asset_id=asset.id OR (COALESCE(r.asset_id,0)=0 AND
 ((asset.file_id>0 AND r.file_id=asset.file_id) OR (asset.cover_file_id>0 AND r.file_id=asset.cover_file_id)
 OR (asset.url<>'' AND r.url_hash=SHA2(asset.url,256)) OR (asset.cover_url<>'' AND r.url_hash=SHA2(asset.cover_url,256)))))`

// 草稿只短暂阻止清理，不授予读取权限，也不能当成已保存的项目引用。
const draftRefActive = "(r.owner_type='canvas_draft' AND r.updated_at>UNIX_TIMESTAMP()-600)"
const lifecycleLive = "(r.active=1 OR " + draftRefActive + ")"
const lifecycleUsed = "EXISTS(SELECT 1 FROM storage_file_ref r WHERE " + lifecycleLive + " AND " + lifecycleMatch + " AND " + lifecycleRef + ")"
const lifecycleLast = "COALESCE((SELECT MAX(r.updated_at) FROM storage_file_ref r WHERE r.active=0 AND r.owner_type<>'canvas_draft' AND " + lifecycleMatch + " AND " + lifecycleRef + "),0)"

// 来源项目仍在（含可恢复项目）时暂停自动过期。活跃项目本身不算引用，不阻止主动删除。
const sourceProjectQuery = "SELECT 1 FROM project p WHERE p.id=" + assetOriginID + " AND p.team_id=asset.team_id AND (p.team_id>0 OR p.user_id=asset.user_id)"
const inTrashProject = "EXISTS(" + sourceProjectQuery + " AND p.deleted_at IS NOT NULL)"
const projectRetainsSource = "EXISTS(" + sourceProjectQuery + ")"

func (f AssetFilter) ValidLifecycle() bool {
	switch f.ProjectState {
	case "", "trashed", "deleted", "unassigned", "active":
	default:
		return false
	}
	switch f.Retention {
	case "", "library", "in_use", "unused", "expiring":
		return true
	case "expired":
		return f.Source == AssetSourceGenerated || f.Source == AssetSourceUpload
	}
	return false
}

func filterLifecycle(q *gorm.DB, f AssetFilter) *gorm.DB {
	if f.Unassigned || f.ProjectState == "unassigned" {
		q = q.Where(assetGroupKey + "=0")
	}
	switch f.ProjectState {
	case "trashed":
		q = q.Where(assetGroupKey + "=-1")
	case "deleted":
		q = q.Where(assetGroupKey + "=0 AND (origin_project_id>0 OR project_id>0)")
	case "active":
		q = q.Where("src_id IS NOT NULL AND src_deleted IS NULL")
	}
	switch f.Retention {
	case "library":
		q = q.Where("library_category<>''")
	case "in_use":
		q = q.Where(lifecycleUsed)
	case "unused", "expiring":
		q = q.Where("COALESCE(library_category,'')='' AND NOT " + lifecycleUsed)
		if f.Retention == "unused" {
			return q.Where("src_deleted IS NULL")
		}
		p := CurrentRetentionPolicy()
		end := time.Now().Unix() + int64(p.NoticeDays)*daySeconds
		if !p.AutomaticDue(end) {
			return q.Where("1=0")
		}
		q = q.Where("src_id IS NULL AND COALESCE(project_id,0)=0").
			Where("retention_policy>0 AND source_expires_at>0 AND source_expires_at<=? AND GREATEST(COALESCE(last_unreferenced_at,0),"+lifecycleLast+")<=?", end, end-int64(p.GraceDays)*daySeconds)
	}
	return q
}

type lifecycleFlags struct {
	Id              int
	Used            bool
	ProjectRetained bool
	ProjectId       int
	ProjectName     string
	Released        int64
}

func lifecycleState(db *gorm.DB, ids []int) (map[int]lifecycleFlags, error) {
	out := make(map[int]lifecycleFlags, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	var rows []lifecycleFlags
	err := db.Model(&Asset{}).Joins(assetOriginJoin).
		Select("id,"+lifecycleUsed+" AS used,(src_id IS NOT NULL OR COALESCE(asset.project_id,0)<>0) AS project_retained,src_id AS project_id,src_name AS project_name,"+lifecycleLast+" AS released").
		Where("id IN ?", ids).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.Id] = r
	}
	return out, nil
}

func decorateLifecycle(list []*Asset, f AssetFilter) error {
	if len(list) == 0 {
		return nil
	}
	var ids []int
	for _, a := range list {
		ids = append(ids, a.Id)
	}
	state, err := lifecycleState(DB, ids)
	if err != nil {
		return err
	}
	p := CurrentRetentionPolicy()
	now := time.Now().Unix()
	for _, a := range list {
		flag, ok := state[a.Id]
		a.InUse = flag.Used
		a.Protected = a.Protected || flag.Used || a.LibraryCategory != ""
		a.SourceExpiresAt = retentionDeadline(*a, flag.Released, p)
		switch {
		case f.Retention == "expired":
			a.RetentionStatus = "expired"
			a.Url, a.CoverUrl, a.StorageKey = "", "", ""
		case !ok:
			a.RetentionStatus = "unknown"
		case a.LibraryCategory != "":
			a.RetentionStatus = "library"
		case flag.Used:
			a.RetentionStatus = "in_use"
		case a.Protected:
			a.RetentionStatus = "recovering"
		case flag.ProjectRetained:
			a.RetentionStatus = "project"
		case a.SourceExpiresAt == 0:
			a.RetentionStatus = "unknown"
		case p.Enabled && a.SourceExpiresAt <= now+int64(p.NoticeDays)*daySeconds:
			a.RetentionStatus = "expiring"
		default:
			a.RetentionStatus = "available"
		}
		if a.Protected || flag.ProjectRetained || !p.Enabled || !ok || a.SourceRemovedAt > 0 {
			a.SourceExpiresAt = 0
		}
	}
	return nil
}

func retentionDeadline(a Asset, released int64, p RetentionPolicy) int64 {
	if a.RetentionPolicy <= 0 || a.SourceExpiresAt <= 0 {
		return 0
	}
	deadline := max(a.SourceExpiresAt, p.AutoAfter)
	if released = max(released, a.LastUnreferencedAt); released > 0 {
		deadline = max(deadline, released+int64(p.GraceDays)*daySeconds)
	}
	return deadline
}

// The caller may exclude only the exact bindings it will remove atomically.
// Untracked legacy references and malformed data are never skipped.
func RetentionProtectedBatch(tx *gorm.DB, assets []Asset, skip func(StorageFileRef) bool) (map[int]bool, error) {
	return retentionProtectedBatch(tx, assets, skip, nil)
}

// 仅永久删除项目时，允许忽略同一事务将删除的旧画布文档。
func retentionProtectedBatch(tx *gorm.DB, assets []Asset, skip func(StorageFileRef) bool, removing projectOwners) (map[int]bool, error) {
	used := map[int]bool{}
	if len(assets) == 0 {
		return used, nil
	}
	if !StorageTrackingEnabled(tx) {
		return nil, ErrAssetCheckIncomplete
	}
	ids := make([]int, 0, len(assets))
	for _, a := range assets {
		ids = append(ids, a.Id)
	}
	if skip == nil {
		// For eligibility only current use matters. Release times are checked
		// by the expiry sweeper, not by each migration preview.
		var flags []lifecycleFlags
		if err := tx.Model(&Asset{}).Select("id,"+lifecycleUsed+" AS used").Where("id IN ?", ids).Scan(&flags).Error; err != nil {
			return nil, err
		}
		for _, id := range ids {
			used[id] = true
		}
		for _, r := range flags {
			used[r.Id] = r.Used
		}
	} else {
		var refs []struct {
			StorageFileRef
			Target int
		}
		if err := tx.Table("asset").Select("asset.id AS target,r.*").Joins("JOIN storage_file_ref r ON "+lifecycleMatch).
			Where("asset.id IN ? AND "+lifecycleLive+" AND "+lifecycleRef, ids).Limit(5001).Scan(&refs).Error; err != nil {
			return nil, err
		}
		if len(refs) > 5000 {
			return nil, ErrAssetCheckIncomplete
		}
		for _, r := range refs {
			if !skip(r.StorageFileRef) {
				used[r.Target] = true
			}
		}
		for _, id := range ids {
			if _, ok := used[id]; !ok {
				used[id] = false
			}
		}
	}
	if err := legacyAssetProtectionExcept(tx, ids, used, removing); err != nil {
		return nil, err
	}
	return used, nil
}

func RetentionProtected(tx *gorm.DB, a Asset, skip func(StorageFileRef) bool) (bool, error) {
	used, err := RetentionProtectedBatch(tx, []Asset{a}, skip)
	return used[a.Id], err
}
