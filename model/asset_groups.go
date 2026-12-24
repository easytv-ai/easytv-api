package model

import "easytv-api/common"

// 部分旧生成记录仅在任务或画布保留了项目编号。优先用记录本身的来源，
// 仅在缺失时反查同一用户和空间的任务。最终还需关联项目核验当前归属。
// 反查分成两段：记了任务编号的按主键取，没记的按结果素材取（两种情况互斥）。
// 写成一个 OR 时两个索引都用不上，每个素材要扫一遍该用户的全部任务。
const assetOriginID = `COALESCE(NULLIF(asset.project_id,0),NULLIF(asset.origin_project_id,0),
 CASE WHEN asset.source='generated' THEN COALESCE((
 SELECT COALESCE(NULLIF(t.project_id,0),c.project_id) FROM generation_task t
 LEFT JOIN canvas c ON c.id=t.canvas_id
 WHERE t.id=asset.task_id AND asset.task_id>0
 AND t.user_id=asset.user_id AND t.team_id=asset.team_id
 AND (t.project_id>0 OR c.project_id>0)),(
 SELECT COALESCE(NULLIF(t.project_id,0),c.project_id) FROM generation_task t
 LEFT JOIN canvas c ON c.id=t.canvas_id
 WHERE COALESCE(asset.task_id,0)=0 AND t.result_asset_id=asset.id
 AND t.user_id=asset.user_id AND t.team_id=asset.team_id
 AND (t.project_id>0 OR c.project_id>0) ORDER BY t.id DESC LIMIT 1))
 WHEN asset.source='compose' THEN (
 SELECT c.project_id FROM compose_job j JOIN canvas c ON c.id=j.canvas_id
 WHERE j.user_id=asset.user_id AND j.team_id=asset.team_id AND c.project_id>0
 AND (j.output_asset_id=asset.id OR EXISTS (SELECT 1 FROM storage_file_ref outref
 WHERE outref.owner_type='compose_job' AND outref.owner_id=j.id AND outref.active=1
 AND outref.slot LIKE 'output.%' AND outref.asset_id=asset.id))
 ORDER BY j.id DESC LIMIT 1) END)`

// 保留 project_id 供恢复、引用核验和到期保护使用。只投影当前空间可见的项目，
// 连接列使用独立别名，避免让既有的来源和生命周期条件产生歧义。
const assetOriginJoin = `LEFT JOIN (
 SELECT id AS src_id, user_id AS src_owner, team_id AS src_team, name AS src_name,
        deleted_at AS src_deleted, trash_assets AS src_follow
 FROM project
) AS origin ON src_id=` + assetOriginID + ` AND src_team=asset.team_id
 AND (src_team>0 OR src_owner=asset.user_id)`

// 0 表示未关联（含归档），-1 表示回收站。项目作者的选择不能带走队友或已收录的素材。
const assetGroupKey = `CASE
 WHEN src_id IS NULL THEN 0
 WHEN src_deleted IS NULL THEN src_id
 WHEN src_follow=1 AND src_owner=asset.user_id AND COALESCE(library_category,'')=''
      AND asset.source_removed_at IS NULL AND COALESCE(asset.purpose,'') NOT IN ('project','auxiliary')
      AND asset.source IN ('generated','compose','upload','import') THEN -1
 ELSE 0 END`

type assetListRow struct {
	Asset
	SrcId      int
	SrcName    string
	Recovering bool
	Bucket     int
}

func (row *assetListRow) displayAsset(viewer int) *Asset {
	a := &row.Asset
	a.Protected = row.Recovering
	a.ProjectRecovering = row.Recovering
	if row.Bucket > 0 || row.Recovering {
		if row.SrcId > 0 {
			a.ProjectId = row.SrcId
		}
		a.OriginProjectId, a.OriginProjectName = a.ProjectId, row.SrcName
	} else if a.ProjectId > 0 || a.UserId != viewer {
		// 异常关联或其他成员的历史快照不可用来查看不可见项目的名称。
		a.OriginProjectName = ""
	}
	switch {
	case row.Bucket > 0:
		a.ProjectState = "active"
	case row.Bucket == -1:
		a.ProjectState = "trashed"
	case a.OriginProjectId > 0 || a.ProjectId > 0:
		a.ProjectState = "deleted" // 可恢复的项目由 project_recovering 区分
	default:
		a.ProjectState = "unassigned"
	}
	if row.Bucket <= 0 {
		a.ProjectId = 0
	}
	return a
}

// 详情从可用性检查得到的同一条记录投影来源。回收中、引用中、收录可同时成立。
func DecorateAssetDetail(a *Asset, viewer int) error {
	var row assetListRow
	q := DB.Model(&Asset{}).Joins(assetOriginJoin).Where("asset.id=? AND asset.user_id=? AND asset.team_id=?", a.Id, a.UserId, a.TeamId)
	if err := q.Select("asset.*, src_name, src_id, src_deleted IS NOT NULL AS recovering, " + assetGroupKey + " AS bucket").Take(&row).Error; err != nil {
		return wrapNotFound(err)
	}
	if row.SourceRemoveReason == "expired" || row.IsAuxiliary() {
		return ErrNotFound
	}
	*a = *row.displayAsset(viewer)
	return decorateLifecycle([]*Asset{a}, AssetFilter{})
}

type AssetGroup struct {
	ProjectId int    `json:"project_id" gorm:"column:bucket"`
	Name      string `json:"name"`
	Total     int64  `json:"total"`
	LatestAt  int64  `json:"latest_at"`
}

// 先按组聚合再分页，展开时沿用资产列表，避免同一项目跨页时出现多个不完整分组。
func GetAssetGroups(filter AssetFilter, page *common.PageInfo) ([]AssetGroup, int64, error) {
	var total int64
	if err := assetListQuery(filter).Select("COUNT(DISTINCT " + assetGroupKey + ")").Scan(&total).Error; err != nil {
		return nil, 0, err
	}
	order := "latest_at DESC, bucket DESC"
	switch filter.Sort {
	case "oldest":
		order = "MIN(asset.created_at) ASC, bucket ASC"
	case "largest":
		order = "MAX(asset.size) DESC, bucket DESC"
	case "smallest":
		order = "MIN(asset.size) ASC, bucket ASC"
	}
	rows := []AssetGroup{}
	err := assetListQuery(filter).Select(assetGroupKey + ` AS bucket,
 MAX(CASE WHEN src_deleted IS NULL THEN src_name ELSE '' END) AS name,
 COUNT(*) AS total, MAX(asset.created_at) AS latest_at`).
		Group("bucket").Order(order).Limit(page.GetPageSize()).Offset(page.GetStartIdx()).Scan(&rows).Error
	return rows, total, err
}
