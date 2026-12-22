package model

import (
	"gorm.io/gorm"
)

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
		var tasks []GenerationTask
		if err := read.Select("id, canvas_id, status, result_asset_id").Where("canvas_id IN ?", canvasIDs).Order("id").Find(&tasks).Error; err != nil {
			return err
		}
		for _, t := range tasks {
			s.record("task", t.Id, t.Status, t.ResultAssetId)
			if t.ResultAssetId > 0 {
				s.results[t.ResultAssetId] = true
			}
			if t.Status == TaskStatusPending || t.Status == TaskStatusRunning {
				s.position = positions[t.CanvasId]
				s.block("task")
				s.liveBlocked = true // 即使画布在回收站，也先等待运行中的任务结束。
			}
		}
		// 排队或执行中的作业仍可能写出旧空间产物，等待终态后重新预览。
		for _, job := range []struct {
			model  any
			states any
		}{
			{&GenerationBatch{}, []string{BatchRunning, BatchPaused}},
			{&ComposeJob{}, []int{ComposeStatusQueued, ComposeStatusRunning}},
			{&MediaJob{}, []int{MediaStatusQueued, MediaStatusRunning}},
		} {
			var active []struct {
				Id       int
				CanvasId int
			}
			if err := read.Model(job.model).Where("canvas_id IN ? AND status IN ?", canvasIDs, job.states).Order("id").Select("id, canvas_id").Find(&active).Error; err != nil {
				return err
			}
			s.record("active", active)
			for _, a := range active {
				s.position = positions[a.CanvasId]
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
	for id := range s.results {
		lookup[id] = true
	}
	q := read.Unscoped().Select("id, user_id, project_id, team_id, import_from, file_id, cover_file_id, url, cover_url, size, deleted_at,library_category,source,purpose,source_removed_at,source_remove_reason,media_purge_proof").
		Where("(project_id = ? AND user_id = ?)", s.project.Id, s.project.UserId)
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
	var assets []Asset
	if err := q.Order("id").Find(&assets).Error; err != nil {
		return err
	}
	// 作者入库的文件和其他项目仍在使用的文件必须留在原空间。只有授权通过的
	// “复制当前版本”可在目标空间另建独立副本并重写引用。
	var check []Asset
	for _, a := range assets {
		if a.UserId != s.project.UserId || a.TeamId != s.project.TeamId || (a.ProjectId != s.project.Id && !s.results[a.Id]) || a.ImportFrom > 0 || a.LibraryCategory != "" {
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
		used, err := RetentionProtectedBatch(read.Session(&gorm.Session{NewDB: true}), group, owners.contains)
		if err != nil {
			return err
		}
		for id, protected := range used {
			if protected {
				s.shared[id] = true
			}
		}
	}
	s.classify(assets)
	return nil
}
