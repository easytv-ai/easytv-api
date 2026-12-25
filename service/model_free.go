package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"easytv-api/common"
	"easytv-api/model"

	"gorm.io/gorm"
)

// ModelPaymentRequired 额度不够覆盖整单，先返回报价，不隐式转为付费。
type ModelPaymentRequired struct {
	Points int
	Model  string
}

func (e *ModelPaymentRequired) Error() string {
	return fmt.Sprintf("本次无法使用免费额度，继续将按整单计费，最多 %d 积分", e.Points)
}

func freeTaskUnits(price *model.ModelPrice, params string) int {
	// 音频参数由 WithAudioDuration / createTranscribeJob 按实际用量重新生成。
	var usage struct {
		Characters int `json:"audio_characters"`
		Duration   int `json:"duration"`
	}
	switch price.FreeQuotaUnit() {
	case "call":
		return 1
	case "character", "second":
		if json.Unmarshal([]byte(params), &usage) != nil {
			return 0
		}
		if price.FreeQuotaUnit() == "second" {
			return usage.Duration
		}
		return usage.Characters
	}
	return 0
}

// 预占额度和创建免费任务原子提交。付费重试仍优先用免费额度。
func insertPricedTask(task *model.GenerationTask, price *model.ModelPrice, points int) error {
	task.FreeUsageId, task.FreeUnits = 0, 0
	if points > 0 && price.HasFreeQuota() {
		units := freeTaskUnits(price, task.Params)
		day := model.ChatUsageDay(time.Now())
		payer, err := PayerForTeam(task.UserId, task.TeamId)
		if err != nil {
			return err
		}
		err = model.DB.Transaction(func(tx *gorm.DB) error {
			id, err := model.ReserveModelFree(tx, price, task.UserId, day, units)
			if err != nil || id == 0 {
				return err
			}
			task.FreeUsageId, task.FreeUnits, task.PointsFrozen, task.PayerId = id, units, 0, payer
			return task.InsertTx(tx)
		})
		if err != nil {
			return &ErrTaskModel{Err: err, Msg: "创建免费任务失败"}
		}
		if task.FreeUsageId > 0 {
			TrackOnce(task.UserId, model.TrackEventFirstTask, map[string]any{"type": task.Type, "model": task.Model})
			return nil
		}
	}
	if task.MaxCharge != nil && points > *task.MaxCharge {
		return &remakePriceIncrease{points: points}
	}
	if task.ModelPaidLimit != nil && points > *task.ModelPaidLimit || (points > 0 && price.HasFreeQuota() && task.ModelPaidLimit == nil && task.MaxCharge == nil) {
		return &ModelPaymentRequired{points, price.Model}
	}
	if price.Unit == model.PriceUnitMillionTokens && points > 0 {
		q := price.TokenQuote()
		if q == nil {
			return errTokenBill
		}
		task.MeterRate = q.USD
		task.DeliveryTag = common.WorkerTag()
	}
	if err := task.Insert(); err != nil {
		return &ErrTaskModel{Err: err, Msg: "创建任务失败"}
	}
	TrackOnce(task.UserId, model.TrackEventFirstTask, map[string]any{"type": task.Type, "model": task.Model})
	if err := FreezeTaskPoints(task, points); err != nil {
		_ = model.SetTaskFailed(task.Id, err.Error())
		if errors.Is(err, model.ErrTaskSkillChanged) {
			return err
		}
		var insufficient model.ErrInsufficientPoints
		if errors.As(err, &insufficient) {
			return err
		}
		return &ErrTaskModel{Err: err, Msg: "积分扣减失败"}
	}
	task.PointsFrozen = points

	return nil
}

type modelPaidLimitKey struct{}

func WithModelPaidLimit(ctx context.Context, limit *int) context.Context {
	if limit == nil {
		return ctx
	}
	return context.WithValue(ctx, modelPaidLimitKey{}, limit)
}

// 没有 GenerationTask 的同步文本服务在成功交付时确认消费，提前返回则退还。
type textAllowance struct {
	id    int
	meter *TokenMeter
}

func (a *textAllowance) commit() { a.id = 0 }

func (a *textAllowance) refund() {
	if a.id == 0 {
		return
	}
	if err := model.ReturnModelFree(model.DB, a.id, 1); err != nil {
		common.SysError(fmt.Sprintf("return model quota %d: %v", a.id, err))
	}
	a.id = 0
}

func reserveTextFree(ctx context.Context, userId int, price *model.ModelPrice, points *int) (textAllowance, error) {
	var a textAllowance
	if *points <= 0 {
		return a, nil
	}
	if price.HasFreeQuota() {
		err := model.DB.Transaction(func(tx *gorm.DB) error {
			var err error
			a.id, err = model.ReserveModelFree(tx, price, userId, model.ChatUsageDay(time.Now()), 1)
			return err
		})
		if err != nil {
			return textAllowance{}, err
		}
		if a.id > 0 {
			*points = 0
			return a, nil
		}
	}
	limit, _ := ctx.Value(modelPaidLimitKey{}).(*int)
	if (limit != nil && *points > *limit) || (limit == nil && price.HasFreeQuota()) {
		return a, &ModelPaymentRequired{*points, price.Model}
	}
	if price.Unit == model.PriceUnitMillionTokens {
		q := price.TokenQuote()
		if q == nil {
			return a, errTokenBill
		}
		a.meter = &TokenMeter{rate: q.USD, name: price.Model}
	}
	return a, nil
}

// 先按预占秒数条件更新任务，再退还原日额度。重复结算或已经取消时不再退。
func refundTranscribeSeconds(taskID, reserved, actual int) error {
	if actual <= 0 || actual >= reserved {
		return nil
	}
	return model.DB.Transaction(func(tx *gorm.DB) error {
		r := tx.Model(&model.GenerationTask{}).Where("id = ? AND status = ? AND free_units = ? AND free_usage_id > 0", taskID, model.TaskStatusRunning, reserved).UpdateColumn("free_units", actual)
		if r.Error != nil || r.RowsAffected == 0 {
			return r.Error
		}
		var task model.GenerationTask
		if err := tx.Select("free_usage_id").Where("id = ?", taskID).Take(&task).Error; err != nil {
			return err
		}
		return model.ReturnModelFree(tx, task.FreeUsageId, reserved-actual)
	})
}
