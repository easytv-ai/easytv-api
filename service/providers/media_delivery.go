package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/service"
	"easytv-api/setting"
	"gorm.io/gorm"
)

type mediaReceipt struct {
	sent, rejected bool
	status         int
	requestID      string
}

type mediaState struct {
	TaskId             string
	Status             string
	Progress           int
	Url, Base64, Error string
}

func parseImageTask(raw []byte) (mediaState, error) {
	var r struct {
		Code any `json:"code"`
		Data struct {
			ID       string `json:"task_id"`
			Status   string `json:"status"`
			Progress any    `json:"progress"`
			Failure  string `json:"fail_reason"`
			Images   []struct {
				URL string `json:"url"`
				B64 string `json:"b64_json"`
			} `json:"images"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &r) != nil || r.Code != nil && !videoCodeOK(r.Code) || r.Data.ID == "" {
		return mediaState{}, errors.New("无法确认图片任务号")
	}
	d := r.Data
	progress, _ := anyNumber(strings.TrimSuffix(anyString(d.Progress), "%"))
	s := mediaState{TaskId: d.ID, Status: normalizeVideoStatus(d.Status), Progress: int(progress), Error: d.Failure}
	if len(d.Images) > 0 {
		s.Url = d.Images[0].URL
		s.Base64 = d.Images[0].B64
	}
	return s, nil
}

func (p *EasyAPIProvider) checkMedia(t *model.GenerationTask) (mediaState, error) {
	var s mediaState
	var err error
	if t.Type == model.TaskTypeImage {
		raw, e := p.callRaw(http.MethodGet, "/v1/images/tasks/"+url.PathEscape(t.ProviderTaskId), nil)
		if e != nil {
			return s, e
		}
		s, err = parseImageTask(raw)
	} else {
		v, e := p.QueryVideosAPITask(t.ProviderTaskId)
		if e != nil {
			return s, e
		}
		s = mediaState{TaskId: v.TaskId, Status: v.Status, Progress: v.Progress, Url: v.Url, Error: v.Error}
	}
	if err == nil && s.TaskId != t.ProviderTaskId {
		return mediaState{}, errors.New("网关任务号不匹配")
	}
	return s, err
}

func mediaWindow(kind string) int64 {
	minutes := common.GetEnvOrDefault("TASK_VIDEO_CONFIRM_MINUTES", 120)
	if kind == model.TaskTypeImage {
		minutes = common.GetEnvOrDefault("TASK_IMAGE_CONFIRM_MINUTES", 40)
	}
	return int64(min(max(minutes, 5), 4320)) * 60
}

// 匹配 EasyAPI 的任务清理上限。每次只续五分钟，按提交起点计时，不随重启重置。
func activeDeadline(started, now int64) int64 {
	minutes := common.GetEnvOrDefault("TASK_GATEWAY_ACTIVE_MINUTES", 4320)
	if started <= 0 || started > now || minutes <= 0 {
		return now
	}
	return min(now+300, started+int64(min(minutes, 4320))*60)
}

func (p *EasyAPIProvider) recordSubmission(task *model.GenerationTask, remote string, r *mediaReceipt, submitErr error) {
	now := common.GetTimestamp()
	// 响应丢失或 5xx 时不能假定网关未建单。没有可靠任务号也不能重新付费提交。
	rejected := !r.sent || r.rejected || r.status >= 400 && r.status < 500 && r.status != 408
	if len(r.requestID) > 100 {
		r.requestID = ""
	}
	if rejected {
		msg := "生成请求未通过，请检查输入或更换模型"
		if submitErr != nil {
			if friendly := friendlyGatewayError(r.status, submitErr.Error()); friendly != "" {
				msg = friendly
			}
			if !r.sent && !strings.ContainsAny(submitErr.Error(), "/\\") && len(submitErr.Error()) < 200 {
				msg = submitErr.Error()
			}
		}
		if r.status == 429 && errors.Is(submitErr, context.DeadlineExceeded) {
			msg = "图片提交超时，预扣积分已退回，请稍后重试"
		}
		if err := service.RejectSubmission(task.Id, r.requestID, msg); err != nil {
			logDeliveryError(task.Id, err)
		}
		return
	}
	if len(remote) > 100 || strings.ContainsAny(remote, "/?#\\") || remote == "." || remote == ".." {
		remote = ""
	}
	fields := map[string]any{"provider_task_id": remote, "provider_request_id": r.requestID, "delivery_state": model.DeliveryWaiting, "delivery_until": now + mediaWindow(task.Type), "delivery_next": now + 3, "progress": 10}
	if remote == "" {
		fields["delivery_state"] = model.DeliveryConfirming
		fields["delivery_until"] = now + 300
		fields["delivery_next"] = now + 300
	}
	for i := 0; i < 5; i++ {
		result := model.DB.Model(&model.GenerationTask{}).Where("id = ? AND status = ? AND delivery_state = ?", task.Id, model.TaskStatusRunning, model.DeliverySubmitting).Updates(fields)
		if result.Error == nil && result.RowsAffected == 1 {
			return
		}
		if result.Error == nil {
			break
		}
		time.Sleep(time.Second << i)
	}
	common.SysError(fmt.Sprintf("media: task %d receipt not persisted (gateway task=%q request=%q)", task.Id, remote, r.requestID))
}

func logDeliveryError(id int, err error) {
	if err != nil && !errors.Is(err, model.ErrTaskStatus) {
		common.SysError(fmt.Sprintf("media: task %d delivery error: %T", id, err))
	}
}

// 数据库是唯一队列。不同实例按 worker_tag 隔离，崩溃后到期的租约可被接管。
func serveDeliveries() {
	slots := make(chan struct{}, 32)
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	var nextLegacyScan, nextTokenScan int64
	for ; ; <-ticker.C {
		now := common.GetTimestamp()
		p := NewFromSettings()
		if len(slots) < cap(slots) && now >= nextTokenScan {
			nextTokenScan = now + 10
			var pending []*model.GenerationTask
			if err := model.DB.Where("delivery_tag=? AND meter_next>0 AND meter_next<=? AND status=?", common.WorkerTag(), now, model.TaskStatusSucceeded).Order("meter_next,id").Limit(min(8, cap(slots)-len(slots))).Find(&pending).Error; err == nil {
				for _, task := range pending {
					slots <- struct{}{}
					go func() { defer func() { <-slots }(); logDeliveryError(task.Id, service.ReconcileTokenBill(task)) }()
				}
			}
		}
		if p != nil && !common.IsDevInstance() && now >= nextLegacyScan {
			nextLegacyScan = now + 300
			// 兼容升级时仍在执行的旧视频，只查询已有任务号。
			model.DB.Model(&model.GenerationTask{}).Where("status = 'running' AND type = 'video' AND provider_task_id <> '' AND delivery_state = ''").Updates(map[string]any{"delivery_state": model.DeliveryWaiting, "delivery_next": now, "delivery_until": now + mediaWindow(model.TaskTypeVideo), "delivery_points": gorm.Expr("points_frozen")})
		}
		count := cap(slots) - len(slots)
		if count == 0 {
			continue
		}
		var tasks []*model.GenerationTask
		err := model.DB.Where("delivery_tag = ? AND delivery_next > 0 AND delivery_next <= ? AND status IN ?", common.WorkerTag(), now, []string{model.TaskStatusRunning, model.TaskStatusFailed, model.TaskStatusSucceeded}).Order("delivery_next, id").Limit(count).Find(&tasks).Error
		if err != nil {
			logDeliveryError(0, err)
			continue
		}
		for _, t := range tasks {
			slots <- struct{}{}
			go func() {
				defer func() { <-slots }()
				logDeliveryError(t.Id, p.deliver(t, now))
			}()
		}
	}
}

func (p *EasyAPIProvider) deliver(t *model.GenerationTask, now int64) error {
	if t.DeliveryNext <= 0 || t.DeliveryNext > now {
		return nil
	}
	lease := now + 120
	if err := model.UpdateDelivery(model.DB, t, map[string]any{"delivery_next": lease}); err != nil {
		return err
	}
	t.DeliveryNext = lease
	if t.Status == model.TaskStatusFailed || t.Status == model.TaskStatusSucceeded {
		return p.reconcile(t, now)
	}
	if t.Status != model.TaskStatusRunning {
		return model.ErrTaskStatus
	}
	if t.DeliveryState == model.DeliveryStored || t.DeliveryObject != "" {
		return p.saveMedia(t, mediaState{}, now)
	}
	var s mediaState
	var err error
	if p != nil && t.ProviderTaskId != "" {
		client := *p.client
		client.Timeout = 30 * time.Second
		poller := *p
		poller.client = &client
		s, err = poller.checkMedia(t)
	}
	if err == nil && s.Status == videoStatusSucceeded {
		return p.saveMedia(t, s, now)
	}
	if t.DeliveryState == model.DeliverySaving {
		return retryDelivery(t, now)
	}
	if err == nil && s.Status == videoStatusFailed {
		msg := friendlyGatewayError(0, s.Error)
		if msg == "" {
			msg = "模型未能完成生成，预扣积分已退回"
		}
		return service.FailDelivery(t, model.DeliveryRejected, msg)
	}
	if now >= t.DeliveryUntil {
		// 已过本地确认期，只有明确的活动状态才续期。断线和 404 不会无限延长占款。
		if err == nil && t.ProviderTaskId != "" && (s.Status == videoStatusQueued || s.Status == videoStatusRunning) {
			until := activeDeadline(t.StartedAt, now)
			if until > now {
				return model.UpdateDelivery(model.DB, t, map[string]any{
					"delivery_state": model.DeliveryConfirming, "delivery_until": until,
					"delivery_next": min(now+60, until), "progress": max(t.Progress, min(s.Progress, 95)),
				})
			}
		}
		return service.FailDelivery(t, model.DeliveryUnknown, "未能确认生成结果，预扣积分已退回，稍后可重新生成")
	}
	state := model.DeliveryWaiting
	delay := int64(8)
	soft := int64(1800)
	if t.Type == model.TaskTypeImage {
		soft = 180
		delay = 4
	}
	if err != nil || s.Status == "" || s.Status == videoStatusUnknown || now-t.StartedAt >= soft {
		state = model.DeliveryConfirming
		delay = 20
	}
	progress := max(t.Progress, min(s.Progress, 95))
	if s.Status == videoStatusQueued {
		progress = max(progress, 15)
	}
	fields := map[string]any{"delivery_state": state, "delivery_next": min(now+delay, t.DeliveryUntil), "progress": progress}
	if progress > t.Progress {
		fields["progress_at"] = now
	}
	return model.UpdateDelivery(model.DB, t, fields)
}

// /v1/generation 只提供消费日志。404、信息不完整或响应串单都不能当成零费用。
func (p *EasyAPIProvider) deliveryCharge(t *model.GenerationTask) *service.DeliveryCharge {
	if p == nil || t.ProviderRequestId == "" {
		return nil
	}
	var invoice struct {
		Data struct {
			ID    string   `json:"id"`
			Model string   `json:"model"`
			Cost  *float64 `json:"total_cost"`
			Quota *int64   `json:"quota"`
		} `json:"data"`
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if err := p.callContext(ctx, http.MethodGet, "/v1/generation?id="+url.QueryEscape(t.ProviderRequestId), nil, &invoice); err != nil {
		return nil
	}
	d := invoice.Data
	if d.ID != t.ProviderRequestId || d.Model != "" && d.Model != t.Model || d.Cost == nil || *d.Cost < 0 {
		return nil
	}
	// EasyAPI 会返回 quota，包括免费请求。不可用缺失或矛盾的零值自动退款。
	if (d.Quota != nil && (*d.Quota < 0 || (*d.Quota == 0) != (*d.Cost == 0))) || (*d.Cost == 0 && d.Quota == nil) {
		return nil
	}
	rate := t.DeliveryUSDRate
	if rate <= 0 {
		// 兼容升级前已提交的任务。
		rate = setting.GetPricingUsdRate()
	}
	points := SuggestPoints(*d.Cost * rate)
	if points < 0 || *d.Cost > 0 && points == 0 {
		return nil
	}
	return &service.DeliveryCharge{USD: *d.Cost, Points: points}
}

// 已交付的任务只结算一次；已退分的任务只记录网关消费，不再交付或回扣。
func (p *EasyAPIProvider) reconcile(t *model.GenerationTask, now int64) error {
	age := now - t.FinishedAt
	bill := p.deliveryCharge(t)
	if t.Status == model.TaskStatusSucceeded {
		if t.DeliveryState != model.DeliveryAccounting {
			return model.ErrTaskStatus
		}
		if bill != nil || age >= 73*3600 {
			return service.SettleDelivered(t, bill)
		}
	} else if bill != nil {
		state := model.DeliveryFree
		if bill.USD > 0 {
			state = model.DeliveryBilled
		}
		return model.UpdateDelivery(model.DB, t, map[string]any{"provider_cost_usd": bill.USD, "provider_points": bill.Points, "delivery_state": state, "delivery_next": 0})
	}
	next := int64(0)
	switch {
	case age < 120 && t.Status == model.TaskStatusSucceeded:
		next = now + 20
	case age < 3600:
		next = now + 300
	case age < 73*3600:
		next = min(now+3600, t.FinishedAt+73*3600)
	}
	fields := map[string]any{"delivery_next": next}
	if p != nil && t.DeliveryState == model.DeliveryUnknown && t.ProviderTaskId != "" {
		if s, err := p.checkMedia(t); err == nil {
			switch s.Status {
			case videoStatusSucceeded:
				fields["delivery_state"] = model.DeliveryMissed
			case videoStatusFailed:
				fields["delivery_state"] = model.DeliveryRejected
			}
		}
	}
	if t.ProviderRequestId == "" && (t.DeliveryState != model.DeliveryUnknown || fields["delivery_state"] != nil) {
		fields["delivery_next"] = 0
	}
	return model.UpdateDelivery(model.DB, t, fields)
}
