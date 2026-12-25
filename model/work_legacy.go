package model

import (
	"errors"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrWorkPublishConsent = errors.New("这部历史作品尚未固定公开内容，请由作者确认当前画布快照或改为仅公开成片")

// NeedsPublishConsent 旧作品下架后，作者可能已改动关联画布。管理员不能代替作者授权。
func (w *Work) NeedsPublishConsent() bool {
	return w.Status != WorkStatusPublished && w.SnapshotId == 0 && (w.ShowProcess && w.CanvasId > 0 || w.CanClone())
}

func adminSubmitWork(id int, fields map[string]any) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		var w Work
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id,status,snapshot_id,canvas_id,show_process,open_source,source_canvas_id,playback_status").Where("id = ?", id).First(&w).Error; err != nil {
			return wrapNotFound(err)
		}
		if !w.PlaybackPublishable() {
			return ErrPlaybackPending
		}
		if w.NeedsPublishConsent() {
			return ErrWorkPublishConsent
		}
		if w.Status != WorkStatusUnlisted && w.Status != WorkStatusRejected {
			return ErrWorkReviewChanged
		}
		fields["status"], fields["review_status"] = WorkStatusPendingReview, WorkReviewPending
		return updateOne(tx.Model(&Work{}).Where("id = ?", id), fields)
	})
}

// LegacyPublicCanvas 旧作品改为快照后，先前拿到作品主行的请求不能继续读取新草稿。
// 在同一条查询里检查公开范围、版本和作品状态，避免读到提交后的私有编辑。
func (w *Work) LegacyPublicCanvas(clone bool) (*Canvas, error) {
	if w.SnapshotId != 0 || w.Status != WorkStatusPublished || (!w.ShowProcess && !w.CanClone()) || (clone && !w.CanClone()) {
		return nil, ErrNotFound
	}
	id := w.ProcessCanvasId()
	if clone {
		id = w.SourceCanvasId
	}
	if id <= 0 {
		return nil, ErrNotFound
	}
	live := DB.Model(&Work{}).Select("1").
		Where("id=? AND user_id=? AND status=? AND COALESCE(snapshot_id,0)=0", w.Id, w.UserId, WorkStatusPublished).
		Where("COALESCE(canvas_id,0)=? AND COALESCE(source_canvas_id,0)=? AND COALESCE(open_source,0)=? AND COALESCE(show_process,0)=?", w.CanvasId, w.SourceCanvasId, w.OpenSource, w.ShowProcess)
	var cv Canvas
	if err := DB.Where("id=? AND user_id=? AND EXISTS (?)", id, w.UserId, live).First(&cv).Error; err != nil {
		return nil, wrapNotFound(err)
	}
	return &cv, nil
}

// 用户保存、队友编辑、版本回滚和剧本写入均从 saveCanvasTx 进入。
// 只有当前已对外展示的旧作品才会冻结；沿用原授权，不将私人画布批量发布。
func freezeBeforeCanvasEdit(tx *gorm.DB, userID, canvasID, version int, fields map[string]any) (int, error) {
	_, hasName := fields["name"]
	_, hasGraph := fields["graph"]
	if !hasGraph && !hasName {
		return 0, nil
	}
	var cv Canvas
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id,user_id,version,name,graph").
		Where("id=? AND user_id=?", canvasID, userID).First(&cv).Error
	if err != nil {
		return 0, wrapNotFound(err)
	}
	if cv.Version != version {
		return 0, ErrCanvasVersionConflict
	}
	if (!hasName || fields["name"] == cv.Name) && (!hasGraph || fields["graph"] == cv.Graph) {
		return 0, nil
	}
	var works []Work
	err = tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("user_id=? AND status=? AND COALESCE(snapshot_id,0)=0", userID, WorkStatusPublished).
		Where("((show_process=1 AND canvas_id=?) OR (open_source=1 AND source_canvas_id>0 AND (canvas_id=? OR source_canvas_id=?)))", canvasID, canvasID, canvasID).
		Order("id").Find(&works).Error
	if err != nil {
		return 0, err
	}
	for i := range works {
		w := &works[i]
		v, _, err := FreezeWorkVersion(tx, w, w, true)
		if err != nil {
			return 0, errors.New("关联作品的原公开版本无法保存，请先关闭该作品的制作过程和做同款")
		}
		if err = tx.Create(v).Error; err != nil {
			return 0, err
		}
		r := tx.Model(&Work{}).Where("id=? AND user_id=? AND status=? AND COALESCE(snapshot_id,0)=0", w.Id, userID, WorkStatusPublished).Update("snapshot_id", v.Id)
		if r.Error != nil {
			return 0, r.Error
		}
		if r.RowsAffected != 1 {
			return 0, ErrPublicationChanged
		}
		if err := pinLegacyWorkLinks(tx, w, v.Id); err != nil {
			return 0, err
		}
	}
	if graph, ok := fields["graph"].(string); ok && graph != cv.Graph {
		if err := syncNodeNames(tx, canvasID, cv.Graph, graph); err != nil {
			return 0, err
		}
	}
	return len(works), nil
}

// 仅固定编辑前同一公开内容时，沿用准确匹配的推荐和参赛关系。
// NULL 表示未登记历史版本，禁止据此猜测或批量补录。作者主动刷新不走此路径。
func pinLegacyWorkLinks(tx *gorm.DB, w *Work, snapshotID int) error {
	hash := PublicationOf(w).WorkMediaHash
	for _, target := range []struct {
		row        any
		id, prefix string
	}{
		{&CampaignEntry{}, "work_id", ""},
		{&UgcSubmission{}, "work_id", ""},
		{&Banner{}, "source_work_id", ""},
		{&Banner{}, "link_work_id", "link_"},
	} {
		col := target.prefix + "work_snapshot_id"
		if err := tx.Model(target.row).Where(target.id+" = ? AND "+col+" = 0 AND "+target.prefix+"work_media_hash = ?", w.Id, hash).Update(col, snapshotID).Error; err != nil {
			return err
		}
	}
	return nil
}
