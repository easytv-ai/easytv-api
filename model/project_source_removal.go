package model

import (
	"slices"

	"easytv-api/common"
	"gorm.io/gorm"
)

func (o projectOwners) ids(table string) []int {
	var ids []int
	for id, selected := range o[table] {
		if selected && id > 0 {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// 旧数据没有来源项目字段时，必须仍有精确归属；新版及已转移的来源不能据此降级匹配。
func removableProjectSource(a Asset, actor int, p Project) bool {
	if actor <= 0 || p.Id <= 0 || p.TeamId < 0 || p.UserId != actor || a.UserId != actor || a.TeamId != p.TeamId ||
		a.ProjectId != p.Id || a.Id <= 0 || a.FileId <= 0 || a.DeletedAt.Valid || a.LibraryCategory != "" ||
		a.Purpose != "" || a.SourceRemovedAt != 0 || a.SourceRemoveReason != "" {
		return false
	}
	switch a.Source {
	case AssetSourceGenerated, AssetSourceCompose, AssetSourceUpload, AssetSourceImport:
	default:
		return false
	}
	if a.RetentionPolicy > 0 {
		return a.OriginProjectId == p.Id
	}
	return (a.RetentionPolicy == 0 || a.RetentionPolicy == legacyAssetWaiting) && a.SourceExpiresAt == 0 &&
		(a.OriginProjectId == 0 || a.OriginProjectId == p.Id)
}

// 预览与确认复用相同检查。确认时调用者已锁定项目及所有素材行，本函数再锁定文件。
func unusedProjectSources(tx *gorm.DB, actor int, p Project, assets []Asset, owners projectOwners, lock bool) ([]int, error) {
	var candidates []Asset
	for _, a := range assets {
		if removableProjectSource(a, actor, p) {
			candidates = append(candidates, a)
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	if !owners["project"][p.Id] {
		return nil, ErrAssetCheckIncomplete
	}
	if lock && len(candidates) > AssetRemovalLimit {
		if err := lockProjectSourceFiles(tx, candidates); err != nil {
			return nil, err
		}
	}
	// 不允许排除任务、作品、工作流或其他项目，即使它们与某张画布的编号相同。
	removing := projectOwners{"project": {p.Id: true}}
	for _, table := range []string{"canvas", "canvas_version", "canvas_timeline"} {
		removing[table] = owners[table]
	}
	removing["canvas_draft"] = owners["canvas"]
	var unused []int
	for group := range slices.Chunk(candidates, AssetRemovalLimit) {
		ids, _, _, err := classifySourceRows(tx, group, lock, removing)
		if err != nil {
			return nil, err
		}
		unused = append(unused, ids...)
	}
	slices.Sort(unused)
	return slices.Compact(unused), nil
}

// 在第一批读取引用快照前锁住后续批次的文件，避免漏看刚写入的 URL 引用。
// 单批时 classifySourceRows 本身已按相同顺序锁定所有文件。
func lockProjectSourceFiles(tx *gorm.DB, candidates []Asset) error {
	ids := make([]int, 0, len(candidates))
	for _, a := range candidates {
		ids = append(ids, a.FileId)
		if a.CoverFileId > 0 {
			ids = append(ids, a.CoverFileId)
		}
	}
	slices.Sort(ids)
	for group := range slices.Chunk(slices.Compact(ids), AssetRemovalLimit) {
		var locked []int
		if err := projectRows(tx.Model(&StorageFile{}), true).Where("id IN ?", group).Order("id").Pluck("id", &locked).Error; err != nil {
			return err
		}
	}
	return nil
}

// 给本次核实的老来源补版本。普通移除和未能立即核验的记录仍保留原保护期。
// 只有本次确认的原件可在同一事务内由 queueFiles 提前复核。
func removeProjectSources(tx *gorm.DB, actor int, p Project, ids []int, policy RetentionPolicy) error {
	if len(ids) == 0 {
		return nil
	}
	if actor <= 0 || p.Id <= 0 || actor != p.UserId || p.TeamId < 0 || !policy.valid() || policy.Revision < 0 {
		return ErrProjectPurgeBlocked
	}
	now := common.GetTimestamp()
	for group := range slices.Chunk(ids, AssetRemovalLimit) {
		r := tx.Model(&Asset{}).Where("id IN ? AND project_id=? AND user_id=? AND team_id=?", group, p.Id, actor, p.TeamId).
			Where("source IN ? AND source_removed_at IS NULL AND COALESCE(source_remove_reason,'')=''", []string{AssetSourceGenerated, AssetSourceCompose, AssetSourceUpload, AssetSourceImport}).
			Where("file_id>0 AND COALESCE(library_category,'')='' AND COALESCE(purpose,'')=''").
			Where(`((retention_policy>0 AND origin_project_id=?) OR
				(COALESCE(retention_policy,0) IN (0,?) AND COALESCE(source_expires_at,0)=0 AND COALESCE(origin_project_id,0) IN (0,?)))`, p.Id, legacyAssetWaiting, p.Id).
			Updates(map[string]any{
				"source_removed_at":    now,
				"source_remove_reason": "project",
				"retention_policy":     gorm.Expr("CASE WHEN retention_policy>0 THEN retention_policy ELSE ? END", policy.Revision+1),
				"recycle_after":        gorm.Expr("GREATEST(COALESCE(recycle_after,0), ?)", now+int64(policy.GraceDays)*daySeconds),
			})
		if r.Error != nil {
			return r.Error
		}
		if r.RowsAffected != int64(len(group)) {
			return ErrProjectPurgeChanged
		}
	}
	return nil
}
