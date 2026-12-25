package service

import (
	"encoding/json"
	"errors"

	"easytv-api/common"
	"easytv-api/model"
)

type BrowserFrameResult struct {
	ItemId        int  `json:"item_id"`
	SourceAssetId int  `json:"source_asset_id"`
	AssetId       int  `json:"asset_id"`
	Failed        bool `json:"failed"`
}

// 升级前的工作室批次也可能还在等待上一镜。保留其它业务的后台抽帧流程。
func browserFrameDependency(it *model.GenerationBatchItem, d model.BatchDepend) bool {
	return d.From == model.BatchDependBrowserFrame ||
		(it.Layer == "video" && it.Type == model.TaskTypeVideo && d.Role == "first_frame" && d.From == model.BatchDependFromLastFrame)
}

// 只在上游成功后向当前用户的工作室请求一帧。页面关闭期间保留 waiting，重开继续。
func fillBrowserFrameRequests(b *model.GenerationBatch, items []*model.GenerationBatchItem) {
	if b.Status != model.BatchRunning || b.RemakeStage != "" {
		return
	}
	byNode := make(map[string]*model.GenerationBatchItem, len(items))
	for _, it := range items {
		byNode[it.NodeId] = it
	}
	var graph map[string]composeGraphNode
	for _, it := range items {
		if it.Status != model.BatchItemWaiting {
			continue
		}
		for _, d := range it.ParseDepends() {
			if !browserFrameDependency(it, d) || d.AssetId > 0 {
				continue
			}
			req := &model.BrowserFrameRequest{}
			if source := byNode[d.NodeId]; source != nil {
				if source.Status != model.BatchItemSucceeded {
					break
				}
				req.SourceAssetId = source.AssetId
			} else {
				req.SourceAssetId = canvasNodeAsset(b, d.NodeId, &graph)
			}
			if price, err := model.GetModelPrice(it.Model); err == nil && price.FrameMatch == 1 {
				req.Width, req.Height = frameTargetSize(it.Params)
			}
			it.BrowserFrame = req
			break
		}
	}
}

// 客户端仅补充图片，任务的提交、预算与审片仍由原批次状态机处理。
func AcceptBrowserFrame(b *model.GenerationBatch, body BrowserFrameResult) error {
	if b.Status != model.BatchRunning || body.ItemId <= 0 {
		return model.ErrBatchStatus
	}
	items, err := model.GetBatchItems(b.Id)
	if err != nil {
		return err
	}
	fillBrowserFrameRequests(b, items)
	for _, it := range items {
		if it.Id != body.ItemId || it.BrowserFrame == nil || it.BrowserFrame.SourceAssetId != body.SourceAssetId {
			continue
		}
		fields := map[string]any{"updated_at": common.GetTimestamp()}
		if body.Failed {
			fields["status"], fields["error"] = model.BatchItemFailed, "浏览器处理首帧失败，请检查素材后重试"
		} else {
			source, err := UsableAsset(b.UserId, b.TeamId, body.SourceAssetId)
			if err != nil || (AssetFrameKind(source) != model.AssetTypeVideo && AssetFrameKind(source) != model.AssetTypeImage) {
				return errors.New("首帧来源不可用")
			}
			frame, err := UsableAsset(b.UserId, b.TeamId, body.AssetId)
			if err != nil || !validBrowserFrame(it.BrowserFrame, frame) {
				return errors.New("首帧图片不可用或尺寸不符")
			}
			deps := it.ParseDepends()
			for i := range deps {
				if browserFrameDependency(it, deps[i]) && deps[i].AssetId == 0 {
					deps[i].From = model.BatchDependBrowserFrame
					deps[i].AssetId = frame.Id
					break
				}
			}
			raw, err := json.Marshal(deps)
			if err != nil {
				return err
			}
			fields["depends"] = string(raw)
		}
		// 旧轮询、多个标签页和暂停/取消不能覆盖已经确认的结果。
		running := model.DB.Model(&model.GenerationBatch{}).Select("id").Where("id = ? AND status = ?", b.Id, model.BatchRunning)
		result := model.DB.Model(&model.GenerationBatchItem{}).
			Where("id = ? AND batch_id IN (?) AND status = ? AND depends = ?", it.Id, running, model.BatchItemWaiting, it.Depends).
			Updates(fields)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return model.ErrBatchStatus
		}
		return nil
	}
	return model.ErrBatchStatus
}

func validBrowserFrame(req *model.BrowserFrameRequest, frame *model.Asset) bool {
	return frame != nil && AssetFrameKind(frame) == model.AssetTypeImage &&
		(req.Width == 0 || req.Height == 0 || (frame.Width == req.Width && frame.Height == req.Height))
}
