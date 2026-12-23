package model

import (
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 只处理原来可见的普通来源。负值是已登记、等待启用的记录，不能重复纳入。
// 已移除来源、加工文件、项目专用副本和附件各自沿用原有规则。
func legacyAssetRows(tx *gorm.DB) *gorm.DB {
	return tx.Model(&Asset{}).
		Where("COALESCE(retention_policy,0)=0 AND source_removed_at IS NULL AND COALESCE(purpose,'')=''").
		Where("source IN ?", []string{AssetSourceGenerated, AssetSourceCompose, AssetSourceUpload, AssetSourceImport})
}

// 项目归属用于核实来源。自动纳入还需排除来源项目仍在的记录。
// 个人空间要匹配作者，团队空间要能核实成员资格，跨空间副本必须有自己的授权。
const legacyScopeSQL = `EXISTS(SELECT 1 FROM user u WHERE u.id=asset.user_id AND u.deleted_at IS NULL AND u.status=1)
 AND (asset.team_id=0 OR EXISTS(SELECT 1 FROM team_member m JOIN team t ON t.id=m.team_id
      WHERE m.team_id=asset.team_id AND m.user_id=asset.user_id AND (m.role='owner' OR m.permission IN ('editor','admin'))))
 AND (asset.project_id=0 OR EXISTS(SELECT 1 FROM project p WHERE p.id=asset.project_id AND p.team_id=asset.team_id
      AND (p.team_id>0 OR p.user_id=asset.user_id)))
 AND (asset.source<>'import' OR EXISTS(SELECT 1 FROM asset_grant g WHERE g.asset_id=asset.id AND g.active=1
      AND g.from_asset_id=asset.import_from AND g.user_id=asset.user_id AND g.team_id=asset.team_id AND g.purpose='import'))`

// 已登记的文件和历史文档 ID 由 RetentionProtectedBatch 处理。早期项目封面和
// 画布和技能示例图可能只留了 URL，没有素材 ID 和引用行。URL 路径按字节匹配，
// 避免逐资产对每份历史文档进行 Unicode 排序规则转换。
func legacyCanvasURL(removing projectOwners) (string, []any) {
	var args []any
	outside := func(table, alias string) string {
		ids := removing.ids(table)
		if len(ids) == 0 {
			return ""
		}
		args = append(args, ids)
		return alias + ".id NOT IN ? AND "
	}
	sql := `EXISTS(SELECT 1 FROM project p WHERE ` + outside("project", "p") + `(p.cover_url=asset.url OR (asset.cover_url<>'' AND p.cover_url=asset.cover_url)))
 OR EXISTS(SELECT 1 FROM canvas c WHERE ` + outside("canvas", "c") + `(c.thumbnail_url=asset.url OR (asset.cover_url<>'' AND c.thumbnail_url=asset.cover_url)
      OR LOCATE(CAST(asset.url AS BINARY),c.graph)>0 OR (asset.cover_url<>'' AND LOCATE(CAST(asset.cover_url AS BINARY),c.graph)>0)))
 OR EXISTS(SELECT 1 FROM canvas_version v WHERE ` + outside("canvas_version", "v") + `(LOCATE(CAST(asset.url AS BINARY),v.graph)>0 OR (asset.cover_url<>'' AND LOCATE(CAST(asset.cover_url AS BINARY),v.graph)>0)))
 OR EXISTS(SELECT 1 FROM canvas_timeline l WHERE ` + outside("canvas_timeline", "l") + `(LOCATE(CAST(asset.url AS BINARY),l.data)>0 OR (asset.cover_url<>'' AND LOCATE(CAST(asset.cover_url AS BINARY),l.data)>0)))
 OR EXISTS(SELECT 1 FROM skill s WHERE s.deleted_at IS NULL AND (LOCATE(CAST(asset.url AS BINARY),s.example_assets)>0 OR (asset.cover_url<>'' AND LOCATE(CAST(asset.cover_url AS BINARY),s.example_assets)>0)))
 OR EXISTS(SELECT 1 FROM skill_version sv WHERE LOCATE(CAST(asset.url AS BINARY),sv.example_assets)>0 OR (asset.cover_url<>'' AND LOCATE(CAST(asset.cover_url AS BINARY),sv.example_assets)>0))
 OR EXISTS(SELECT 1 FROM canvas_workflow w WHERE w.deleted_at IS NULL AND
      (w.cover_url=asset.url OR LOCATE(CAST(asset.url AS BINARY),w.graph)>0 OR (asset.cover_url<>'' AND (w.cover_url=asset.cover_url OR LOCATE(CAST(asset.cover_url AS BINARY),w.graph)>0))))`
	return sql, args
}

// 调用方在确认时按 ID 锁住资产；文件也按 ID 读取并锁定。试算只读。
// 此处只确定是否允许开始计时，不能替代到期和最终清理两次复核。
func classifyLegacyAssets(tx *gorm.DB, rows []Asset, lock bool) (eligible []int, protected, unresolved int, err error) {
	return classifyAssetRows(tx, rows, lock, nil, classifyLegacy)
}

// 主动清理也核验已登记的普通来源。仅项目彻删能排除其锁定的同批子记录。
func classifySourceRows(tx *gorm.DB, rows []Asset, lock bool, removing projectOwners) (eligible []int, protected, unresolved int, err error) {
	return classifyAssetRows(tx, rows, lock, removing, classifySource)
}

type assetCheckScope uint8

const (
	classifyLegacy assetCheckScope = iota
	classifySource
	classifyLastLibraryEntry
)

func classifyAssetRows(tx *gorm.DB, rows []Asset, lock bool, removing projectOwners, scope assetCheckScope) (eligible []int, protected, unresolved int, err error) {
	if len(rows) == 0 {
		return nil, 0, 0, nil
	}
	if !StorageTrackingEnabled(tx) || tx.Statement.SkipHooks || tx.DryRun {
		return nil, 0, 0, ErrAssetCheckIncomplete
	}
	var ids, fileIDs []int
	for _, a := range rows {
		ids = append(ids, a.Id)
		if a.FileId > 0 {
			fileIDs = append(fileIDs, a.FileId)
		}
		if a.CoverFileId > 0 {
			fileIDs = append(fileIDs, a.CoverFileId)
		}
	}
	var files []StorageFile
	if len(fileIDs) > 0 {
		q := tx.Where("id IN ?", fileIDs).Order("id")
		if lock {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := q.Find(&files).Error; err != nil {
			return nil, 0, 0, err
		}
	}
	byID := make(map[int]StorageFile, len(files))
	for _, f := range files {
		byID[f.Id] = f
	}
	var refs []StorageFileRef
	if err := tx.Where("owner_type='asset' AND owner_id IN ? AND active=1", ids).Find(&refs).Error; err != nil {
		return nil, 0, 0, err
	}
	bindings := map[int]bindingSet{}
	for _, r := range refs {
		if bindings[r.OwnerId] == nil {
			bindings[r.OwnerId] = bindingSet{}
		}
		bindings[r.OwnerId][r.Slot] = r
	}
	var skip func(StorageFileRef) bool
	checkRows, projectGuard, verify := legacyAssetRows(tx), inTrashProject, legacyBindingsVerified
	switch scope {
	case classifyLegacy:
		projectGuard = projectRetainsSource
	case classifySource:
		checkRows = tx.Model(&Asset{}).Where("source_removed_at IS NULL AND COALESCE(purpose,'')='' AND COALESCE(library_category,'')=''")
		verify = sourceBindingsVerified
	case classifyLastLibraryEntry:
		checkRows = tx.Model(&Asset{}).Where("source_removed_at>0 AND source_remove_reason IN ('manual','project') AND COALESCE(purpose,'')='' AND library_category<>''")
		verify = lastLibraryBindingsVerified
	}
	if len(removing) > 0 {
		skip = removing.contains
		projectGuard = "0"
	}
	used, err := retentionProtectedBatch(tx, rows, skip, removing)
	if err != nil {
		return nil, 0, 0, err
	}
	// 仅有明确原件身份且没有已知依赖的记录需要扫描旧画布长文本。
	// 大批旧文件缺少绑定时，不对每个文件重复执行全表 URL 查找。
	var lookup []int
	valid := map[int]bool{}
	for _, a := range rows {
		used[a.Id] = used[a.Id] || (scope != classifyLastLibraryEntry && a.LibraryCategory != "") || a.StorageCheck == "referenced"
		if !used[a.Id] && verify(a, byID, bindings[a.Id]) {
			valid[a.Id] = true
			lookup = append(lookup, a.Id)
		}
	}
	var checks []struct {
		Id               int
		Verified, Pinned bool
	}
	urlCheck, args := legacyCanvasURL(removing)
	if err := checkRows.Select("id, ("+legacyScopeSQL+") AS verified, ("+projectGuard+
		" OR IF(asset.id IN ?, ("+urlCheck+"),0)) AS pinned", append([]any{lookup}, args...)...).Where("id IN ?", ids).Scan(&checks).Error; err != nil {
		return nil, 0, 0, err
	}
	verified := map[int]bool{}
	for _, check := range checks {
		verified[check.Id] = check.Verified
		used[check.Id] = used[check.Id] || check.Pinned
	}
	for _, a := range rows {
		switch {
		case used[a.Id]:
			protected++
		case !verified[a.Id] || !valid[a.Id]:
			unresolved++
		default:
			eligible = append(eligible, a.Id)
		}
	}
	return eligible, protected, unresolved, nil
}

func legacyBindingsVerified(a Asset, files map[int]StorageFile, refs bindingSet) bool {
	return a.RetentionPolicy == 0 && a.SourceExpiresAt == 0 && sourceBindingsVerified(a, files, refs)
}

func sourceBindingsVerified(a Asset, files map[int]StorageFile, refs bindingSet) bool {
	return a.SourceRemovedAt == 0 && a.SourceRemoveReason == "" && ordinaryBindingsVerified(a, files, refs)
}

func lastLibraryBindingsVerified(a Asset, files map[int]StorageFile, refs bindingSet) bool {
	return a.LibraryCategory != "" && a.SourceRemovedAt > 0 && (a.SourceRemoveReason == "manual" || a.SourceRemoveReason == "project") &&
		ordinaryBindingsVerified(a, files, refs)
}

func ordinaryBindingsVerified(a Asset, files map[int]StorageFile, refs bindingSet) bool {
	if a.Id <= 0 || a.UserId <= 0 || a.TeamId < 0 || a.ProjectId < 0 || a.DeletedAt.Valid ||
		a.Purpose != "" || a.MediaPurgeProof != "" || a.MediaReviewedAt != 0 || a.StorageRetryAt != 0 ||
		(a.StorageCheck != "" && a.StorageCheck != "registered") {
		return false
	}
	for _, r := range refs {
		if r.AssetId != 0 || r.RequiresAsset {
			return false
		}
	}
	if !matchesPurgeBinding(a, files[a.FileId], refs["original"], false) {
		return false
	}
	if a.CoverUrl != "" || a.CoverFileId != 0 {
		return len(refs) == 2 && matchesPurgeBinding(a, files[a.CoverFileId], refs["cover"], true)
	}
	return len(refs) == 1
}
