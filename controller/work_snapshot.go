package controller

import (
	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/service"
	"gorm.io/gorm"
)

// 只应用影响公开内容和授权的字段。相同的历史参数原样重发不会把旧作品隐式升级为快照。
func nextWorkSnapshot(w *model.Work, fields map[string]any) (model.Work, bool) {
	next := *w
	if v, ok := fields["show_process"].(bool); ok {
		next.ShowProcess = v
	}
	if v, ok := fields["open_source"].(int); ok {
		next.OpenSource = v
	}
	if v, ok := fields["source_canvas_id"].(int); ok {
		next.SourceCanvasId = v
	}
	if v, ok := fields["cover_url"].(string); ok {
		next.CoverUrl = v
	}
	if v, ok := fields["cover_asset_id"].(int); ok {
		next.CoverAssetId = v
	}
	scope := next.ShowProcess != w.ShowProcess || next.OpenSource != w.OpenSource ||
		(next.CanClone() && next.SourceCanvasId != w.SourceCanvasId)
	cover := next.CoverUrl != w.CoverUrl || next.CoverAssetId != w.CoverAssetId
	return next, scope || (w.SnapshotId > 0 && cover)
}

// publishWork 创建时 fields 为 nil。作品行、快照和文件绑定同一事务提交。
// 旧记录仅在作者更改授权或主动刷新时升级，编辑标题、上下架不会读取最新画布。
func publishWork(w *model.Work, fields map[string]any, refresh bool) error {
	return publishWorkWithPlayback(w, fields, refresh, nil)
}

func publishWorkWithPlayback(w *model.Work, fields map[string]any, refresh bool, job *model.PlaybackJob) error {
	create := fields == nil
	next, changed := nextWorkSnapshot(w, fields)
	if !create && !w.PlaybackPublishable() && (fields["status"] == model.WorkStatusPublished || changed || refresh) {
		return model.ErrPlaybackPending
	}
	if !create && !refresh && fields["status"] == model.WorkStatusPublished && w.NeedsPublishConsent() && next.NeedsPublishConsent() {
		return model.ErrWorkPublishConsent
	}
	if !create && fields["status"] == model.WorkStatusPublished {
		if w.Status != model.WorkStatusUnlisted {
			return model.ErrWorkReviewChanged
		}
		fields["status"], fields["review_status"], fields["remark"] = model.WorkStatusPendingReview, model.WorkReviewPending, ""
	}
	if !create && !changed && !refresh {
		// 旧页面重复回传相同权限时不覆盖另一窗口刚撤销的授权。
		delete(fields, "show_process")
		delete(fields, "open_source")
		if next.SourceCanvasId == w.SourceCanvasId {
			delete(fields, "source_canvas_id")
		}
		if len(fields) == 0 {
			return nil
		}
		return model.UpdateWorkFields(w.UserId, w.Id, fields)
	}
	var source *model.Canvas
	err := model.DB.Transaction(func(tx *gorm.DB) error {
		now := common.GetTimestamp()
		if create {
			next.CreatedAt, next.UpdatedAt = now, now
			next.Status, next.ReviewStatus, next.PublishedAt = model.WorkStatusPendingReview, model.WorkReviewPending, 0
			if err := model.BindPlayback(tx, &next, job); err != nil {
				return err
			}
			if err := tx.Create(&next).Error; err != nil {
				return err
			}
			fields = map[string]any{}
		}
		version, src, err := model.FreezeWorkVersion(tx, w, &next, refresh)
		if err != nil {
			return err
		}
		if err := tx.Create(version).Error; err != nil {
			return err
		}
		source = src
		if src != nil || !next.CanClone() {
			fields["template_meta"] = ""
			next.TemplateMeta = ""
		}
		fields["snapshot_id"], fields["updated_at"] = version.Id, now
		q := tx.Model(&model.Work{}).Where("id = ? AND user_id = ? AND COALESCE(snapshot_id, 0) = ?", next.Id, next.UserId, w.SnapshotId)
		if !create {
			q = q.Where("status = ? AND COALESCE(show_process,0) = ? AND COALESCE(open_source,0) = ? AND COALESCE(source_canvas_id,0) = ?", w.Status, w.ShowProcess, w.OpenSource, w.SourceCanvasId).
				Where("COALESCE(cover_asset_id,0) = ? AND BINARY COALESCE(cover_url, '') = ?", w.CoverAssetId, w.CoverUrl)
		}
		result := q.Updates(fields)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return model.ErrNotFound
		}
		next.SnapshotId = version.Id
		return nil
	})
	if err != nil {
		return err
	}
	*w = next
	if source != nil {
		go service.SnapshotWorkTemplate(w.Id, w.SnapshotId, source)
	}
	return nil
}
