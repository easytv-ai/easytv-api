package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/setting"

	"gorm.io/gorm"
)

const (
	remakeTrim     = "trimming"
	remakeGenerate = "generating"
	remakeMerge    = "composing"
)

type remakePriceIncrease struct{ points int }

func (e *remakePriceIncrease) Error() string { return "当前报价超过已确认的预算" }

func needsRemakeApproval(b *model.GenerationBatch) bool {
	return b.RemakeStage == remakeGenerate && b.EstimatePoints > b.BudgetPoints
}

func ApproveRemakeBudget(b *model.GenerationBatch, amount int) error {
	if b.Status != model.BatchPaused || !needsRemakeApproval(b) || amount != b.EstimatePoints {
		return errors.New("请刷新后确认最新的复刻预算")
	}
	return changeRemake(model.DB.Where("estimate_points = ? AND budget_points = ?", amount, b.BudgetPoints), b,
		map[string]any{"budget_points": amount, "status": model.BatchRunning, "pause_reason": ""})
}

type RemakeRequest struct {
	SourceAssetId int    `json:"source_asset_id"`
	MergeNodeId   string `json:"merge_node_id"`
	Cuts          []struct {
		NodeId string  `json:"node_id"`
		Start  float64 `json:"start"`
		End    float64 `json:"end"`
	} `json:"cuts"`
}

// 客户端只提交源资产与时间区间，不能传入待运行的任务编号或合成 URL。
func prepareRemake(uid, team int, cv *model.Canvas, req BatchRequest, nodes map[string]composeGraphNode) (*model.MediaJob, map[string]int, error) {
	r := req.Remake
	if r == nil {
		return nil, nil, nil
	}
	if setting.IsMediaActionDisabled("viral_remake") || !MediaProcessingAvailable() {
		return nil, nil, errors.New("后台复刻暂不可用")
	}
	if req.BudgetPoints < 0 {
		return nil, nil, errors.New("复刻预算无效")
	}
	if r.MergeNodeId != "" {
		if _, ok := nodes[r.MergeNodeId]; !ok || len(r.MergeNodeId) > 64 || len(req.Items) < 2 || len(req.Items) > ComposeMaxClips || setting.IsMediaActionDisabled("compose") {
			return nil, nil, fmt.Errorf("请确认合成节点和拼接设置，支持 2 至 %d 段", ComposeMaxClips)
		}
	}
	byNode := make(map[string]*BatchItemRequest)
	for i := range req.Items {
		it := &req.Items[i]
		if it.Type != model.TaskTypeVideo || it.Layer != "viral_shot" || it.NodeId == "" || it.NodeId == r.MergeNodeId {
			return nil, nil, errors.New("复刻批次只能包含视频分镜")
		}
		frames := 0
		for _, dep := range it.Depends {
			if dep.From == model.BatchDependFromLastFrame {
				frames++
			}
		}
		if frames > 1 || (frames > 0 && setting.IsMediaActionDisabled("extract_frame")) {
			return nil, nil, errors.New("复刻需要可用的单个上一镜末帧")
		}
		byNode[it.NodeId] = it
	}
	if len(r.Cuts) == 0 {
		return nil, nil, nil
	}
	if setting.IsMediaActionDisabled("trim_ranges") {
		return nil, nil, errors.New("多段裁剪已关闭")
	}
	src, err := ResolveOwnedAsset(uid, team, r.SourceAssetId)
	if err != nil || src.Type != model.AssetTypeVideo {
		return nil, nil, errors.New("复刻原片不可用")
	}
	if err := checkMediaQueue(uid, team); err != nil {
		return nil, nil, err
	}
	slots := make(map[string]int)
	ranges := make([]mediaCutRange, len(r.Cuts))
	for i, c := range r.Cuts {
		it := byNode[c.NodeId]
		if it == nil || slots[c.NodeId] != 0 {
			return nil, nil, errors.New("裁剪区间与分镜不匹配")
		}
		// 原片超限时先移去引用，裁完后再用实际片段完整校验和计费。
		refs := make([]BatchInput, 0, len(it.Inputs))
		found := false
		for _, in := range it.Inputs {
			if in.Role == "reference_video" {
				if found || in.AssetId != src.Id {
					return nil, nil, errors.New("参考视频与原片不一致")
				}
				found = true
				continue
			}
			refs = append(refs, in)
		}
		if !found {
			return nil, nil, errors.New("缺少裁剪的原视频引用")
		}
		it.Inputs = refs
		slots[c.NodeId] = i + 1
		ranges[i] = mediaCutRange{Start: c.Start, End: c.End}
	}
	params := map[string]any{"ranges": ranges}
	if _, err := parseTrimRanges(params, src.Duration); err != nil {
		return nil, nil, err
	}
	raw, _ := json.Marshal(params)
	return &model.MediaJob{UserId: uid, TeamId: team, ProjectId: cv.ProjectId, CanvasId: cv.Id, Action: "trim_ranges", Engine: model.MediaEngineLocal, WorkerTag: common.WorkerTag(), Params: string(raw), SourceAssetId: src.Id}, slots, nil
}

func fillRemakeProgress(b *model.GenerationBatch) {
	if b.Status != model.BatchRunning && b.Status != model.BatchPaused {
		return
	}
	switch b.RemakeStage {
	case remakeTrim:
		if j, e := model.GetUserMediaJob(b.UserId, b.TrimJobId); e == nil {
			b.RemakeProgress = j.Progress
		}
	case remakeMerge:
		if j, e := model.GetUserComposeJob(b.UserId, b.ComposeJobId); e == nil {
			b.RemakeProgress = j.Progress
		}
	}
}

func failRemakeStage(b *model.GenerationBatch, reason string) {
	reason = truncate(firstNonEmptyString(reason, "媒体处理失败"), 500)
	if changeRemake(model.DB, b, map[string]any{"status": model.BatchDone, "remake_error": reason, "failed": 1, "finished_at": common.GetTimestamp()}) == nil {
		model.PushNotification(b.UserId, model.NotificationTypeTask, "复刻处理失败", reason, fmt.Sprintf("/canvas?id=%d", b.CanvasId))
	}
}

// 阶段切换和关联作业在同一事务中提交。暂停、停止或另一实例先推进时整个事务回滚。
func changeRemake(tx *gorm.DB, b *model.GenerationBatch, fields map[string]any) error {
	fields["updated_at"] = common.GetTimestamp()
	r := tx.Model(&model.GenerationBatch{}).Where("id = ? AND status = ? AND remake_stage = ? AND trim_job_id = ? AND compose_job_id = ?", b.Id, b.Status, b.RemakeStage, b.TrimJobId, b.ComposeJobId).Updates(fields)
	if r.Error != nil {
		return r.Error
	}
	if r.RowsAffected != 1 {
		return model.ErrBatchStatus
	}
	return nil
}

func advanceRemakeStage(b *model.GenerationBatch, items []*model.GenerationBatchItem) {
	if b.RemakeStage == remakeMerge {
		j, err := model.GetUserComposeJob(b.UserId, b.ComposeJobId)
		if err != nil {
			if errors.Is(err, model.ErrNotFound) {
				failRemakeStage(b, "合成任务不存在")
			}
			return
		}
		switch j.Status {
		case model.ComposeStatusFailed:
			failRemakeStage(b, j.Error)
		case model.ComposeStatusDone:
			if j.OutputAssetId <= 0 || j.OutputUrl == "" {
				failRemakeStage(b, "合成任务没有成片")
				return
			}
			_ = changeRemake(model.DB, b, map[string]any{"status": model.BatchDone, "remake_stage": "done", "output_asset_id": j.OutputAssetId, "output_url": j.OutputUrl, "finished_at": common.GetTimestamp()})
		}
		return
	}
	j, err := model.GetUserMediaJob(b.UserId, b.TrimJobId)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			failRemakeStage(b, "裁剪任务不存在")
		}
		return
	}
	if j.Status == model.MediaStatusFailed {
		failRemakeStage(b, j.Error)
		return
	}
	if j.Status != model.MediaStatusDone {
		return
	}
	total, err := priceTrimmedShots(b, items, j.ParseOutputs())
	if err != nil {
		failRemakeStage(b, err.Error())
		return
	}
	fields := map[string]any{"remake_stage": remakeGenerate, "estimate_points": total}
	if total > b.BudgetPoints {
		fields["status"] = model.BatchPaused
		fields["pause_reason"] = fmt.Sprintf("裁剪后预计 %d 积分，超过确认的 %d 积分，请确认新预算", total, b.BudgetPoints)
	}
	err = model.DB.Transaction(func(tx *gorm.DB) error {
		if err := changeRemake(tx, b, fields); err != nil {
			return err
		}
		for _, it := range items {
			if err := tx.Model(&model.GenerationBatchItem{}).Where("id = ? AND batch_id = ?", it.Id, b.Id).Updates(map[string]any{"inputs": it.Inputs, "estimate": it.Estimate, "trim_asset_id": it.TrimAssetId, "trim_url": it.TrimUrl}).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil && !errors.Is(err, model.ErrBatchStatus) {
		common.SysError("remake: " + err.Error())
	}
}

func bindTrimmedShot(it *model.GenerationBatchItem, outputs []model.MediaOutput) error {
	if it.TrimSlot == 0 {
		return nil
	}
	if it.TrimSlot < 1 || it.TrimSlot > len(outputs) {
		return errors.New("裁剪结果缺失")
	}
	out := outputs[it.TrimSlot-1]
	if out.Type != model.AssetTypeVideo || out.AssetId <= 0 || out.Duration <= 0 || out.Url == "" {
		return errors.New("裁剪结果无效")
	}
	var inputs []BatchInput
	if err := json.Unmarshal([]byte(it.Inputs), &inputs); err != nil {
		return err
	}
	raw, _ := json.Marshal(append([]BatchInput{{AssetId: out.AssetId, Role: "reference_video"}}, inputs...))
	it.Inputs = string(raw)
	it.TrimAssetId = out.AssetId
	it.TrimUrl = out.Url
	return nil
}

func priceTrimmedShots(b *model.GenerationBatch, items []*model.GenerationBatchItem, outputs []model.MediaOutput) (int, error) {
	member := IsMemberForPricing(b.UserId, b.TeamId)
	total := 0
	for _, it := range items {
		if err := bindTrimmedShot(it, outputs); err != nil {
			return 0, err
		}
		if err := checkVideoRequest(&model.GenerationTask{UserId: b.UserId, TeamId: b.TeamId, Type: it.Type, Model: it.Model, Params: it.Params, Inputs: it.Inputs}, len(it.ParseDepends()) > 0); err != nil {
			return 0, err
		}
		estimate, _, err := EstimateTaskPointsWithInputs(it.Type, it.Model, it.Params, it.Inputs, member)
		if err != nil {
			return 0, err
		}
		it.Estimate = estimate
		total += estimate
	}
	return total, nil
}

var errFramePending = errors.New("正在等待末帧")

// 同一镜只入队一次。调度进程不下载视频，也不调用本机 FFmpeg。
func remakeFrame(b *model.GenerationBatch, it *model.GenerationBatchItem, video *model.Asset) (*model.Asset, error) {
	if it.FrameJobId == 0 {
		if !MediaProcessingAvailable() {
			return nil, errFramePending
		}
		if err := CheckStorage(b.UserId, b.TeamId, 0); err != nil {
			return nil, err
		}
		maxQueue, perUser := mediaQueueLimits()
		if int(model.CountQueuedMediaJobsByUser(b.UserId)) >= perUser || int(model.CountQueuedMediaJobs()) >= maxQueue {
			return nil, errFramePending
		}
		job := &model.MediaJob{UserId: b.UserId, TeamId: b.TeamId, ProjectId: b.ProjectId, CanvasId: b.CanvasId,
			WorkerTag: b.WorkerTag, Action: "extract_frame", Engine: model.MediaEngineLocal, Params: `{"at":"last"}`, SourceAssetId: video.Id, CreatedAt: common.GetTimestamp()}
		err := model.DB.Transaction(func(tx *gorm.DB) error {
			if err := tx.Create(job).Error; err != nil {
				return err
			}
			r := tx.Model(&model.GenerationBatchItem{}).Where("id = ? AND batch_id = ? AND status = ? AND frame_job_id = 0", it.Id, b.Id, model.BatchItemWaiting).Update("frame_job_id", job.Id)
			if r.Error != nil {
				return r.Error
			}
			if r.RowsAffected != 1 {
				return model.ErrBatchStatus
			}
			return nil
		})
		if err != nil && !errors.Is(err, model.ErrBatchStatus) {
			common.SysError("enqueue remake frame: " + err.Error())
		}
		return nil, errFramePending
	}
	j, err := model.GetUserMediaJob(b.UserId, it.FrameJobId)
	if err != nil {
		return nil, err
	}
	if j.Action != "extract_frame" || j.SourceAssetId != video.Id {
		return nil, errors.New("末帧任务与上一镜不匹配")
	}
	switch j.Status {
	case model.MediaStatusFailed:
		return nil, errors.New(firstNonEmptyString(j.Error, "末帧提取失败"))
	case model.MediaStatusDone:
		outputs := j.ParseOutputs()
		if len(outputs) != 1 || outputs[0].Type != model.AssetTypeImage || outputs[0].AssetId <= 0 {
			return nil, errors.New("末帧提取结果无效")
		}
		return &model.Asset{Id: outputs[0].AssetId, Type: model.AssetTypeImage}, nil
	}
	return nil, errFramePending
}

func remakeClips(items []*model.GenerationBatchItem, lookup func(int) (*model.Asset, error)) ([]model.ComposeClip, error) {
	clips := make([]model.ComposeClip, 0, len(items))
	for i, it := range items {
		if it.Seq != i || it.Status != model.BatchItemSucceeded || it.AssetId <= 0 {
			return nil, errors.New("分镜未全部完成")
		}
		a, err := lookup(it.AssetId)
		if err != nil || a.Type != model.AssetTypeVideo || !isFetchableUrl(a.Url) {
			return nil, fmt.Errorf("第 %d 段视频不可用", i+1)
		}
		volume := 1.0
		clips = append(clips, model.ComposeClip{NodeId: it.NodeId, AssetId: a.Id, Url: a.Url, Duration: a.Duration, OrigVolume: &volume})
	}
	return clips, nil
}

func enqueueRemakeCompose(b *model.GenerationBatch, items []*model.GenerationBatchItem) {
	if !MediaProcessingAvailable() || model.CountQueuedComposeJobsByUser(b.UserId) >= model.ComposeMaxQueuePerUser || model.CountQueuedComposeJobs() >= model.ComposeMaxQueue {
		return
	}
	if setting.IsMediaActionDisabled("compose") {
		failRemakeStage(b, "合成已关闭")
		return
	}
	if err := CheckStorage(b.UserId, b.TeamId, 0); err != nil {
		failRemakeStage(b, err.Error())
		return
	}
	clips, err := remakeClips(items, func(id int) (*model.Asset, error) { return model.GetUserAsset(b.UserId, id) })
	if err != nil {
		failRemakeStage(b, err.Error())
		return
	}
	var params map[string]any
	_ = json.Unmarshal([]byte(items[0].Params), &params)
	raw, _ := json.Marshal(clips)
	job := &model.ComposeJob{CanvasId: b.CanvasId, UserId: b.UserId, TeamId: b.TeamId, WorkerTag: b.WorkerTag, Clips: string(raw), CreatedAt: common.GetTimestamp(),
		Aspect: firstNonEmptyString(paramString(params, "ratio"), paramString(params, "aspect_ratio"), "16:9"), Resolution: strings.ToLower(paramString(params, "resolution")),
		Watermark: setting.GetGrowthConfig().ComposeWatermark && !IsMemberForPricing(b.UserId, b.TeamId)}
	err = model.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(job).Error; err != nil {
			return err
		}
		return changeRemake(tx, b, map[string]any{"compose_job_id": job.Id, "remake_stage": remakeMerge})
	})
	if err != nil && !errors.Is(err, model.ErrBatchStatus) {
		common.SysError("enqueue remake compose: " + err.Error())
	}
}

func retryRemakeStage(b *model.GenerationBatch) (int64, error) {
	fields := map[string]any{"remake_error": "", "failed": 0, "finished_at": 0, "status": model.BatchRunning}
	var retry *model.MediaJob
	if b.RemakeStage == remakeTrim {
		if err := checkMediaQueue(b.UserId, b.TeamId); err != nil {
			return 0, err
		}
		j, err := model.GetUserMediaJob(b.UserId, b.TrimJobId)
		if err != nil {
			return 0, err
		}
		if j.Status == model.MediaStatusFailed {
			retry = &model.MediaJob{UserId: b.UserId, TeamId: b.TeamId, CanvasId: b.CanvasId, ProjectId: b.ProjectId, WorkerTag: b.WorkerTag, Action: j.Action, Engine: j.Engine, Params: j.Params, SourceAssetId: j.SourceAssetId, CreatedAt: common.GetTimestamp()}
		}
	} else {
		fields["remake_stage"] = remakeGenerate
		fields["compose_job_id"] = 0
	}
	err := model.DB.Transaction(func(tx *gorm.DB) error {
		if retry != nil {
			if err := tx.Create(retry).Error; err != nil {
				return err
			}
			fields["trim_job_id"] = retry.Id
		}
		return changeRemake(tx, b, fields)
	})
	if err != nil {
		return 0, err
	}
	return 1, nil
}
