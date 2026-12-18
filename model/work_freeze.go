package model

import (
	"encoding/json"
	"errors"

	"easytv-api/common"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 在作品事务内按 ID 顺序锁定实际公开的画布，防止来源被删除或并发修改时拼出不一致的两个版本。
func lockWorkCanvases(tx *gorm.DB, w *Work) (map[int]*Canvas, error) {
	list := map[int]*Canvas{}
	if !w.ShowProcess && !w.CanClone() {
		return list, nil
	}
	processId := w.ProcessCanvasId()
	if processId <= 0 {
		return nil, errors.New("公开制作过程需要指定画布")
	}
	ids := []int{processId}
	if w.CanClone() && w.SourceCanvasId != processId {
		ids = append(ids, w.SourceCanvasId)
	}
	var canvases []*Canvas
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Select("id, user_id, graph, name, updated_at").
		Where("user_id = ? AND id IN ?", w.UserId, ids).Order("id").Find(&canvases).Error; err != nil {
		return nil, err
	}
	if len(canvases) != len(ids) {
		return nil, ErrNotFound
	}
	for _, cv := range canvases {
		if cv.Graph != "" && !json.Valid([]byte(cv.Graph)) {
			return nil, errors.New("无法解析发布画布")
		}
		list[cv.Id] = cv
	}
	return list, nil
}

// 收窄范围、单独更换封面时复用原公开内容，不能顺带把作者尚未发布的编辑公开。
func FreezeWorkVersion(tx *gorm.DB, previous, next *Work, refresh bool) (*WorkVersion, *Canvas, error) {
	v := &WorkVersion{WorkId: next.Id, UserId: next.UserId, AssetId: next.AssetId,
		CoverAssetId: next.CoverAssetId, CoverUrl: next.CoverUrl, VideoUrl: next.VideoUrl, CreatedAt: common.GetTimestamp()}
	if !next.ShowProcess && !next.CanClone() {
		return v, nil, nil
	}
	v.CanvasId = next.ProcessCanvasId()
	if next.CanClone() {
		v.SourceCanvasId = next.SourceCanvasId
	}
	reuse := !refresh && previous.SnapshotId > 0 && (previous.ShowProcess || previous.CanClone()) &&
		previous.ProcessCanvasId() == v.CanvasId && (!next.CanClone() || previous.CanClone() && previous.SourceCanvasId == v.SourceCanvasId)
	if reuse {
		old, err := WorkSnapshot(tx, previous)
		if err != nil {
			return nil, nil, err
		}
		if old.CanvasId != v.CanvasId || !json.Valid([]byte(old.Graph)) {
			return nil, nil, ErrNotFound
		}
		v.Graph = old.Graph
		if next.CanClone() {
			if old.SourceCanvasId != v.SourceCanvasId || !json.Valid([]byte(old.Data)) {
				return nil, nil, ErrNotFound
			}
			v.Data, v.CloneHints = old.Data, old.CloneHints
		}
		return v, nil, nil
	}
	canvases, err := lockWorkCanvases(tx, next)
	if err != nil {
		return nil, nil, err
	}
	process, err := BuildWorkProcess(tx, next, canvases[v.CanvasId])
	if err != nil {
		return nil, nil, err
	}
	b, err := json.Marshal(process)
	if err != nil {
		return nil, nil, err
	}
	v.Graph = string(b)
	src := canvases[v.SourceCanvasId]
	if src != nil {
		v.Data = SanitizeSharedGraph(src.Graph)
		v.CloneHints, err = freezeCloneHints(tx, src)
		if err != nil {
			return nil, nil, err
		}
	}
	return v, src, nil
}
