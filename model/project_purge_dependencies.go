package model

import (
	"slices"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 旧项目登记与到期回收共用同一套归属检查。只有到期回收事务能执行变更。
type projectLinks struct {
	blocked     map[int]bool
	generating  map[int]bool
	screenplays map[int][]int
	works       map[int][]workUnlink
	locked      bool
}

type workUnlink struct {
	id     int
	fields map[string]any
}

func inspectProjectLinks(tx *gorm.DB, projects []Project, canvases map[int][]int, lock bool) (projectLinks, error) {
	links := projectLinks{blocked: map[int]bool{}, generating: map[int]bool{}, screenplays: map[int][]int{}, works: map[int][]workUnlink{}, locked: lock}
	var ids, canvasIDs []int
	owners, parent := map[int]int{}, map[int]int{}
	for _, p := range projects {
		ids = append(ids, p.Id)
		owners[p.Id] = p.UserId
		for _, id := range canvases[p.Id] {
			parent[id] = p.Id
			canvasIDs = append(canvasIDs, id)
		}
	}
	if len(ids) == 0 {
		return links, nil
	}
	if lock {
		tx = tx.Clauses(clause.Locking{Strength: "UPDATE"}).Session(&gorm.Session{})
	}
	key, target := "project_id IN ?", any(ids)
	if len(ids) == 1 {
		key, target = "project_id=?", ids[0]
	}
	var works []Work
	if err := tx.Select("id,user_id,project_id,canvas_id,source_canvas_id,status,snapshot_id,show_process,open_source").
		Where(key+" OR canvas_id IN ? OR source_canvas_id IN ?", target, canvasIDs, canvasIDs).
		Order("id").Find(&works).Error; err != nil {
		return links, err
	}
	for _, w := range works {
		if w.Id <= 0 {
			return links, ErrProjectPurgeBlocked
		}
		targets := [3]int{w.ProjectId, parent[w.CanvasId], parent[w.SourceCanvasId]}
		for i, id := range targets {
			owner, ok := owners[id]
			if !ok || id <= 0 || slices.Contains(targets[:i], id) {
				continue
			}
			fields, safe := unlinkWorkFields(w, id, parent)
			if owner != w.UserId || !safe {
				links.blocked[id] = true
			} else if len(fields) > 0 {
				links.works[id] = append(links.works[id], workUnlink{w.Id, fields})
			}
		}
	}
	var scripts []Screenplay
	if err := tx.Select("id,user_id,project_id,canvas_id,status").
		Where(key+" OR canvas_id IN ?", target, canvasIDs).Order("id").Find(&scripts).Error; err != nil {
		return links, err
	}
	for _, sp := range scripts {
		pid, cid := sp.ProjectId, parent[sp.CanvasId]
		if sp.Status == ScreenplayStatusGenerating && owners[pid] == sp.UserId && owners[pid] > 0 {
			links.generating[pid] = true
		}
		finished := sp.Status == ScreenplayStatusFailed || sp.Status == ScreenplayStatusReady || sp.Status == ScreenplayStatusBuilt
		if !finished || sp.Id <= 0 || owners[pid] <= 0 || owners[pid] != sp.UserId || sp.CanvasId != 0 && cid != pid {
			// 跨项目记录要同时保护关联两端，不能只拦当前页中按项目编号命中的一端。
			if owners[pid] != 0 {
				links.blocked[pid] = true
			}
			if cid > 0 {
				links.blocked[cid] = true
			}
			continue
		}
		links.screenplays[pid] = append(links.screenplays[pid], sp.Id)
	}
	return links, nil
}

// 作品独立保留，绝不改写发布状态、原件、封面及作品版本。
// 已固定的制作过程和做同款仍要用发布时的画布编号校验快照，读取不依赖画布表。
// 未固定的公开作品则继续受 captureRemovedOwners 保护，不能擅自关闭公开范围。
func unlinkWorkFields(w Work, projectID int, parent map[int]int) (map[string]any, bool) {
	fields := map[string]any{}
	if w.ProjectId == projectID {
		fields["project_id"] = 0
	}
	process, source := parent[w.CanvasId] == projectID, parent[w.SourceCanvasId] == projectID
	if w.SnapshotId == 0 && w.Status == WorkStatusPublished &&
		(process && (w.ShowProcess || w.OpenSource == 1) || source && w.OpenSource == 1) {
		return nil, false
	}
	if process && !(w.SnapshotId > 0 && (w.ShowProcess || w.CanClone())) {
		fields["canvas_id"] = 0
		if w.ShowProcess {
			fields["show_process"] = false
		}
		// 不允许移除制作画布后自动改为公开另一张来源画布的制作过程。
		if w.CanClone() {
			fields["open_source"] = 0
		}
	}
	if source && !(w.SnapshotId > 0 && w.CanClone()) {
		fields["source_canvas_id"] = 0
		if w.OpenSource == 1 {
			fields["open_source"] = 0
		}
	}
	return fields, true
}

func (links projectLinks) release(tx *gorm.DB, p Project) error {
	if !links.locked || links.blocked[p.Id] {
		return ErrProjectPurgeBlocked
	}
	for _, work := range links.works[p.Id] {
		r := tx.Model(&Work{}).Where("id=? AND user_id=?", work.id, p.UserId).Omit("updated_at").Updates(work.fields)
		if r.Error != nil {
			return r.Error
		}
		if r.RowsAffected != 1 {
			return ErrProjectPurgeBlocked
		}
	}
	if ids := links.screenplays[p.Id]; len(ids) > 0 {
		r := tx.Unscoped().Where("project_id=? AND user_id=? AND id IN ?", p.Id, p.UserId, ids).
			Where("status IN ?", []int{ScreenplayStatusFailed, ScreenplayStatusReady, ScreenplayStatusBuilt}).
			Delete(&Screenplay{})
		if r.Error != nil {
			return r.Error
		}
		if r.RowsAffected != int64(len(ids)) {
			return ErrProjectPurgeBlocked
		}
	}
	return nil
}
