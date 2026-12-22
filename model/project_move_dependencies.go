package model

import (
	"gorm.io/gorm"
)

// 引用以表和行标识。同一个数字在三个业务表中可能指向不同对象。
type projectOwners map[string]map[int]bool

func (o projectOwners) add(table string, ids ...int) {
	if o[table] == nil {
		o[table] = make(map[int]bool)
	}
	for _, id := range ids {
		o[table][id] = true
	}
}

func (o projectOwners) contains(r StorageFileRef) bool {
	return o[r.OwnerType][r.OwnerId]
}

// 主体不会随项目一起移动，目标空间必须能直接使用原主体。
func (s *projectMoveScan) canKeepSubject(row Subject) bool {
	if row.TeamId != s.target {
		return false
	}
	if s.target == 0 {
		return row.UserId == s.project.UserId
	}
	return row.Shared == 1
}

// 直接读业务快照以兼容未建立文件索引的旧项目；可恢复画布、版本及时间线同样要检查。
// 每批解析完即释放原文；摘要固定查询顺序，不依赖 map 迭代或秒级更新时间。
func (s *projectMoveScan) readDependencies(read *gorm.DB) error {
	owners := projectOwners{"project": {s.project.Id: true}}
	var canvasIDs []int
	trashed := map[int]bool{}
	positions := map[int]ProjectMoveBlocker{}
	var canvases []Canvas
	err := read.Unscoped().Select("id, user_id, name, version, graph, thumbnail_url, deleted_at, share_enabled, share_token").Where("project_id = ?", s.project.Id).
		FindInBatches(&canvases, 32, func(_ *gorm.DB, _ int) error {
			for _, cv := range canvases {
				owners.add("canvas", cv.Id)
				canvasIDs = append(canvasIDs, cv.Id)
				s.position = ProjectMoveBlocker{Kind: "canvas", CanvasId: cv.Id, Version: cv.Version, InTrash: cv.DeletedAt.Valid}
				positions[cv.Id] = s.position
				trashed[cv.Id] = cv.DeletedAt.Valid
				if !cv.DeletedAt.Valid {
					s.activeCanvases++
					if s.copyCanvasHashes != nil {
						s.copyCanvasHashes[cv.Id] = digest(cv.Graph)
					}
				}
				s.record("canvas", cv.Id, cv.UserId, cv.Name, cv.Version, digest(cv.Graph), cv.ThumbnailUrl, cv.DeletedAt.Valid, cv.ShareEnabled, digest(cv.ShareToken))
				if cv.ShareEnabled || cv.ShareToken != "" {
					s.clearShare = true
				}
				if cv.UserId != s.project.UserId {
					s.block("owner")
				}
				s.document(cv.Graph)
				s.url(cv.ThumbnailUrl)
			}
			return nil
		}).Error
	if err != nil {
		return err
	}
	if len(canvasIDs) > 0 {
		var versions []CanvasVersion
		err = read.Select("id, canvas_id, version, graph").Where("canvas_id IN ?", canvasIDs).
			FindInBatches(&versions, 32, func(_ *gorm.DB, _ int) error {
				for _, v := range versions {
					owners.add("canvas_version", v.Id)
					s.position = ProjectMoveBlocker{Kind: "version", CanvasId: v.CanvasId, Version: v.Version, InTrash: trashed[v.CanvasId]}
					s.record("version", v.Id, v.CanvasId, v.Version, digest(v.Graph))
					s.document(v.Graph)
				}
				return nil
			}).Error
		if err != nil {
			return err
		}
		var timelines []CanvasTimeline
		if err := read.Select("id, canvas_id, version, data, locked").Where("canvas_id IN ?", canvasIDs).Order("id").Find(&timelines).Error; err != nil {
			return err
		}
		for _, t := range timelines {
			owners.add("canvas_timeline", t.Id)
			s.position = ProjectMoveBlocker{Kind: "timeline", CanvasId: t.CanvasId, Version: t.Version, InTrash: trashed[t.CanvasId]}
			s.record("timeline", t.Id, t.CanvasId, t.Version, digest(t.Data), t.Locked)
			if t.Locked && !s.position.InTrash {
				s.CopyBlockedReason = "locked"
			}
			if !s.position.InTrash && s.copyTimelines != nil {
				s.copyTimelines[t.CanvasId] = t
			}
			s.document(t.Data)
		}
	}
	// 旧作业可能只保留项目编号。不能在挂项目、不挂画布的上传或生成写回前换空间。
	{
		var tasks []GenerationTask
		if err := read.Select("id, user_id, team_id, project_id, canvas_id, status, result_asset_id, result_url").Where("(project_id=? OR canvas_id IN ?)", s.project.Id, canvasIDs).Order("id").Find(&tasks).Error; err != nil {
			return err
		}
		for _, t := range tasks {
			s.record("task", t.Id, t.UserId, t.TeamId, t.ProjectId, t.CanvasId, t.Status, t.ResultAssetId)
			pos, linked := positions[t.CanvasId]
			if t.ResultAssetId > 0 && t.Status == TaskStatusSucceeded && t.UserId == s.project.UserId && t.TeamId == s.project.TeamId &&
				(t.ProjectId == 0 || t.ProjectId == s.project.Id) && (t.CanvasId == 0 || linked) && t.ResultUrl != "" {
				if _, seen := s.outputTasks[t.ResultAssetId]; seen {
					s.outputTasks[t.ResultAssetId] = GenerationTask{} // 多条任务声称同一结果，不推断来源
				} else {
					s.outputTasks[t.ResultAssetId] = t
				}
			}
			if t.Status == TaskStatusPending || t.Status == TaskStatusRunning {
				s.position = ProjectMoveBlocker{Kind: "project"}
				if linked {
					s.position = pos
				}
				s.block("task")
				s.liveBlocked = true // 即使画布在回收站，也先等待运行中的任务结束。
			}
		}
		// 排队或执行中的作业仍可能写出旧空间产物，等待终态后重新预览。
		for _, job := range projectDependencies([]int{s.project.Id}, canvasIDs) {
			switch job.row.(type) {
			case *GenerationTask, *CanvasTimeline:
				continue
			}
			var active []struct {
				ProjectId int
				CanvasId  int
			}
			// 上传预占以 request_hash 为主键，按各依赖表实际具备的关联列读取。
			if err := read.Model(job.row).Where(job.where, job.args...).Order(job.columns).Select(job.columns).Find(&active).Error; err != nil {
				return err
			}
			s.record("active", job.columns, active)
			for _, a := range active {
				s.position = ProjectMoveBlocker{Kind: "project"}
				if pos, ok := positions[a.CanvasId]; ok {
					s.position = pos
				}
				s.block("task")
				s.liveBlocked = true
			}
		}
	}
	if len(s.subjects) > 0 {
		var rows []Subject
		if err := read.Select("id, user_id, team_id, shared, version").Where("id IN ?", moveIDs(s.subjects)).Order("id").Find(&rows).Error; err != nil {
			return err
		}
		allowed := map[int]bool{}
		for _, row := range rows {
			s.record("subject", row.Id, row.UserId, row.TeamId, row.Shared, row.Version)
			allowed[row.Id] = s.canKeepSubject(row)
		}
		for _, id := range moveIDs(s.subjects) {
			if !allowed[id] {
				s.ReplacementCount++
				s.report("subject", s.subjects[id])
			}
		}
	}
	lookup := map[int]bool{}
	for id := range s.ids {
		lookup[id] = true
	}
	q := read.Unscoped().Model(&Asset{}).Select("id, user_id, project_id, origin_project_id, task_id, team_id, import_from, file_id, cover_file_id, url, cover_url, size, deleted_at,library_category,source,purpose,source_removed_at,source_remove_reason,media_purge_proof,"+assetOriginID+" AS resolved_origin").
		Where("(user_id=? AND (project_id=? OR (COALESCE(project_id,0)=0 AND team_id=? AND "+assetOriginID+"=?)))", s.project.UserId, s.project.Id, s.project.TeamId, s.project.Id)
	if len(lookup) > 0 {
		if s.target > 0 {
			q = q.Or("((user_id = ? OR team_id = ?) AND id IN ?)", s.project.UserId, s.target, moveIDs(lookup))
		} else {
			q = q.Or("(user_id = ? AND id IN ?)", s.project.UserId, moveIDs(lookup))
			// 同一团队素材常同时保存了 ID 和地址。仅在作者仍是成员时查源团队的引用行，
			// 由 classify 合并重复的阻塞项；队友的素材不因能查到就可以带回个人空间。
			if s.project.TeamId > 0 && len(s.ids) > 0 && len(s.urls) > 0 {
				q = q.Or("(team_id = ? AND id IN ? AND EXISTS (SELECT 1 FROM team_member WHERE team_id = ? AND user_id = ?))",
					s.project.TeamId, moveIDs(s.ids), s.project.TeamId, s.project.UserId)
			}
		}
	}
	if len(s.urls) > 0 {
		urls := s.sortedURLs()
		// 限定作者或目标空间后再匹配地址；内存再做大小写敏感比对。
		if s.target > 0 {
			q = q.Or("((user_id = ? OR team_id = ?) AND (url IN ? OR cover_url IN ?))", s.project.UserId, s.target, urls, urls)
		} else {
			q = q.Or("(user_id = ? AND (url IN ? OR cover_url IN ?))", s.project.UserId, urls, urls)
		}
	}
	var sources []struct {
		Asset
		ResolvedOrigin int
	}
	if err := q.Order("id").Find(&sources).Error; err != nil {
		return err
	}
	assets := make([]Asset, 0, len(sources))
	for _, row := range sources {
		a := row.Asset
		if row.ResolvedOrigin == s.project.Id && a.ProjectId == 0 && a.UserId == s.project.UserId && a.TeamId == s.project.TeamId {
			if a.OriginProjectId == 0 && a.Source == AssetSourceGenerated && !s.matchesTask(a) {
				s.block("owner")
			} else {
				s.results[a.Id] = true
			}
		}
		assets = append(assets, a)
	}
	// 作者入库的文件和其他项目仍在使用的文件必须留在原空间。只有授权通过的
	// “复制当前版本”可在目标空间另建独立副本并重写引用。
	var check []Asset
	for _, a := range assets {
		if !s.ownsSource(a) || a.TeamId != s.project.TeamId || a.ImportFrom > 0 || a.LibraryCategory != "" {
			continue
		}
		if !StorageTrackingEnabled(read) {
			if a.FileId > 0 || a.CoverFileId > 0 {
				return ErrAssetCheckIncomplete
			}
			continue
		}
		check = append(check, a)
	}
	for len(check) > 0 {
		group := check[:min(len(check), AssetRemovalLimit)]
		check = check[len(group):]
		used, err := retentionProtectedBatch(read.Session(&gorm.Session{NewDB: true}), group, owners.contains, owners)
		if err != nil {
			return err
		}
		for id, protected := range used {
			if protected {
				s.shared[id] = true
			}
		}
		// 旧版画布和封面可能只有 URL，既没有素材 ID 也没有引用行。
		// 排除同一项目同时迁移的文档，其他项目或历史版本命中则仅允许授权复制。
		var unverified []int
		for _, a := range group {
			if !used[a.Id] && a.Url != "" {
				unverified = append(unverified, a.Id)
			}
		}
		if len(unverified) > 0 {
			var shared []int
			refs, args := legacyCanvasURL(owners)
			if err := read.Session(&gorm.Session{NewDB: true}).Unscoped().Model(&Asset{}).
				Where("id IN ?", unverified).Where("("+refs+")", args...).Pluck("id", &shared).Error; err != nil {
				return err
			}
			for _, id := range shared {
				s.shared[id] = true
			}
		}
	}
	s.classify(assets)
	return nil
}

// 空间迁出时，队友的历史留在原团队。先保存迁出前可见的项目名，
// 不再让个人项目继续关联原团队的素材或覆盖其来源快照。
func archiveProjectPeers(tx *gorm.DB, p Project) error {
	if p.TeamId <= 0 || p.Id <= 0 || p.UserId <= 0 {
		return ErrProjectMoveChanged
	}
	var rows []Asset
	if err := projectRows(tx.Unscoped(), true).
		Select("id,user_id,team_id,project_id,deleted_at,media_purge_proof").
		Where("team_id=? AND user_id<>?", p.TeamId, p.UserId).
		Where(`(project_id=? OR (COALESCE(project_id,0)=0 AND deleted_at IS NULL
 AND (source_removed_at IS NULL OR source_remove_reason='expired') AND COALESCE(purpose,'')='' AND `+assetOriginID+"=?))", p.Id, p.Id).
		Order("id").Find(&rows).Error; err != nil {
		return err
	}
	authors := map[int][]Asset{}
	for _, a := range rows {
		if !projectSourceInSpace(p, a.UserId, a.TeamId) || a.UserId == p.UserId {
			return ErrProjectMoveChanged
		}
		authors[a.UserId] = append(authors[a.UserId], a)
	}
	for _, author := range moveIDs(authors) {
		if err := archiveProjectSources(tx, p, author, authors[author]); err != nil {
			return err
		}
	}
	return nil
}
