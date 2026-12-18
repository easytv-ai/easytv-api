package model

import "sort"

// 仅展示本项目内的位置。未授权、已删除、从未存在的外部引用统一返回同一原因。
type ProjectMoveBlocker struct {
	Kind     string `json:"kind"`
	CanvasId int    `json:"canvas_id,omitempty"`
	Version  int    `json:"version,omitempty"`
	InTrash  bool   `json:"in_trash,omitempty"`
	Reason   string `json:"reason"`
}

func (b ProjectMoveBlocker) historical() bool { return b.InTrash || b.Kind == "version" }

const moveLocationLimit = 8

// 每个引用保留少量位置，优先保留当前画布或时间线。不能因历史命中太多，
// 把当前版本仍在使用的依赖误判为“仅历史引用”。
type moveLocations []ProjectMoveBlocker

func (l moveLocations) live() bool { return len(l) > 0 && !l[0].historical() }

func (l moveLocations) add(p ProjectMoveBlocker) moveLocations {
	for _, v := range l {
		if v == p {
			return l
		}
	}
	if len(l) > moveLocationLimit {
		if !p.historical() && !l.live() {
			l[0] = p
		}
		return l
	}
	l = append(l, p)
	if !p.historical() && !l.live() {
		l[0], l[len(l)-1] = p, l[0]
	}
	return l
}

func (s *projectMoveScan) block(reason string) {
	s.ReplacementCount++
	s.report(reason, moveLocations{s.position})
}

func (s *projectMoveScan) report(reason string, locations moveLocations) {
	for _, b := range locations {
		if !b.historical() {
			s.liveBlocked = true
		}
		b.Reason = reason
		if s.Blockers = s.Blockers.add(b); len(s.Blockers) > moveLocationLimit {
			s.BlockersTruncated = true
		}
	}
}

func (s *projectMoveScan) finishBlockers() {
	sort.Slice(s.Blockers, func(i, j int) bool {
		a, b := s.Blockers[i], s.Blockers[j]
		if a.historical() != b.historical() {
			return !a.historical()
		}
		if a.CanvasId != b.CanvasId {
			return a.CanvasId < b.CanvasId
		}
		if a.Version != b.Version {
			return a.Version > b.Version
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.Reason < b.Reason
	})
	if len(s.Blockers) > moveLocationLimit {
		s.Blockers = s.Blockers[:moveLocationLimit]
	}
	if s.CanMove {
		s.CopyBlockedReason = ""
		return
	}
	switch {
	case s.liveBlocked || len(s.Blockers) == 0:
		s.CopyBlockedReason = "current"
	case s.activeCanvases == 0:
		s.CopyBlockedReason = "empty"
	case s.project.TeamId > 0 && s.target > 0:
		s.CopyBlockedReason = "team"
	case len(s.copySources) > 200:
		s.CopyBlockedReason = "limit"
	}
	s.CanCopyCurrent = s.CopyBlockedReason == ""
}
