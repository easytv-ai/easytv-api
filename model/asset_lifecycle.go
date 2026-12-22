package model

import (
	"gorm.io/gorm"
	"time"
)

// A result pointer on a terminal job is not a separate user decision to keep
// the output. In-flight jobs, inputs and unknown bindings remain protective.
const lifecycleRef = `r.owner_type <> 'asset' AND NOT (
 (r.owner_type='generation_task' AND r.slot='result' AND EXISTS(SELECT 1 FROM generation_task t WHERE t.id=r.owner_id AND t.status='succeeded' AND t.result_asset_id=asset.id AND t.user_id=asset.user_id AND t.team_id=asset.team_id))
 OR (r.owner_type='compose_job' AND (r.slot='output' OR r.slot LIKE 'output.%') AND EXISTS(SELECT 1 FROM compose_job j WHERE j.id=r.owner_id AND j.status=2 AND j.user_id=asset.user_id AND j.team_id=asset.team_id))
 OR (r.owner_type='media_job' AND (r.slot='output' OR r.slot LIKE 'output.%') AND EXISTS(SELECT 1 FROM media_job m WHERE m.id=r.owner_id AND m.status=2 AND m.user_id=asset.user_id AND m.team_id=asset.team_id)))`
const lifecycleMatch = `(r.asset_id=asset.id OR (COALESCE(r.asset_id,0)=0 AND
 ((asset.file_id>0 AND r.file_id=asset.file_id) OR (asset.cover_file_id>0 AND r.file_id=asset.cover_file_id)
 OR (asset.url<>'' AND r.url_hash=SHA2(asset.url,256)) OR (asset.cover_url<>'' AND r.url_hash=SHA2(asset.cover_url,256)))))`
const lifecycleUsed = "EXISTS(SELECT 1 FROM storage_file_ref r WHERE r.active=1 AND " + lifecycleMatch + " AND " + lifecycleRef + ")"
const lifecycleLast = "COALESCE((SELECT MAX(r.updated_at) FROM storage_file_ref r WHERE r.active=0 AND " + lifecycleMatch + " AND " + lifecycleRef + "),0)"
const inTrashProject = "EXISTS(SELECT 1 FROM project p WHERE p.id=asset.project_id AND p.team_id=asset.team_id AND (p.team_id>0 OR p.user_id=asset.user_id) AND p.deleted_at IS NOT NULL)"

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
		q = q.Where("project_id=0 AND COALESCE(origin_project_id,0)=0")
	}
	switch f.ProjectState {
	case "trashed":
		q = q.Where(inTrashProject)
	case "deleted":
		q = q.Where("project_id=0 AND origin_project_id>0")
	case "active":
		q = q.Where("project_id>0 AND NOT " + inTrashProject)
	}
	switch f.Retention {
	case "library":
		q = q.Where("library_category<>''")
	case "in_use":
		q = q.Where(lifecycleUsed)
	case "unused", "expiring":
		q = q.Where("COALESCE(library_category,'')='' AND NOT " + lifecycleUsed + " AND NOT " + inTrashProject)
		if f.Retention == "expiring" {
			p := CurrentRetentionPolicy()
			if !p.Enabled {
				return q.Where("1=0")
			}
			end := time.Now().Unix() + int64(p.NoticeDays)*daySeconds
			q = q.Where("source_expires_at>0 AND source_expires_at<=? AND "+lifecycleLast+"<=?", end, end-int64(p.GraceDays)*daySeconds)
		}
	}
	return q
}

type lifecycleFlags struct {
	Id       int
	Used     bool
	Released int64
}

func lifecycleState(db *gorm.DB, ids []int) (map[int]lifecycleFlags, error) {
	out := make(map[int]lifecycleFlags, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	var rows []lifecycleFlags
	err := db.Model(&Asset{}).Select("id,"+lifecycleUsed+" AS used,"+lifecycleLast+" AS released").Where("id IN ?", ids).Scan(&rows).Error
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
	var ids, projects []int
	for _, a := range list {
		ids = append(ids, a.Id)
		if a.ProjectId > 0 {
			projects = append(projects, a.ProjectId)
		}
	}
	lookup := map[int]Project{}
	if len(projects) > 0 {
		var rows []Project
		if err := inAssetLibrarySpace(DB.Unscoped().Model(&Project{}), f.UserId, f.TeamId).Select("id,name,deleted_at").Where("id IN ?", projects).Find(&rows).Error; err != nil {
			return err
		}
		for _, r := range rows {
			lookup[r.Id] = r
		}
	}
	state, err := lifecycleState(DB, ids)
	if err != nil {
		return err
	}
	p := CurrentRetentionPolicy()
	now := time.Now().Unix()
	for _, a := range list {
		a.ProjectState = "unassigned"
		if a.OriginProjectId > 0 || a.ProjectId > 0 {
			a.ProjectState = "deleted"
		}
		if project, ok := lookup[a.ProjectId]; ok {
			a.ProjectState = "active"
			if project.DeletedAt.Valid {
				a.ProjectState = "trashed"
			}
			a.OriginProjectName = project.Name
			a.OriginProjectId = project.Id
		} else if a.ProjectId > 0 || a.UserId != f.UserId {
			a.OriginProjectName = ""
		}
		flag, ok := state[a.Id]
		a.Protected = flag.Used || a.LibraryCategory != "" || a.ProjectState == "trashed"
		a.SourceExpiresAt = retentionDeadline(*a, flag.Released, p)
		switch {
		case f.Retention == "expired":
			a.RetentionStatus = "expired"
			a.Url, a.CoverUrl, a.StorageKey = "", "", ""
		case !ok:
			a.RetentionStatus = "unknown"
		case a.LibraryCategory != "":
			a.RetentionStatus = "library"
		case a.Protected:
			a.RetentionStatus = "in_use"
		case a.SourceExpiresAt == 0:
			a.RetentionStatus = "unknown"
		case p.Enabled && a.SourceExpiresAt <= now+int64(p.NoticeDays)*daySeconds:
			a.RetentionStatus = "expiring"
		default:
			a.RetentionStatus = "available"
		}
		if a.Protected || !p.Enabled || !ok {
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
			Where("asset.id IN ? AND r.active=1 AND "+lifecycleRef, ids).Limit(5001).Scan(&refs).Error; err != nil {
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
	if err := legacyAssetProtection(tx, ids, used); err != nil {
		return nil, err
	}
	return used, nil
}

func RetentionProtected(tx *gorm.DB, a Asset, skip func(StorageFileRef) bool) (bool, error) {
	used, err := RetentionProtectedBatch(tx, []Asset{a}, skip)
	return used[a.Id], err
}
