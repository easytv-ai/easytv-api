package service

import (
	"math"

	"easytv-api/common"
	"easytv-api/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// DeliveryCharge 仅来自按原请求号查得的消费记录。Points 是折合积分，可能高于用户报价。
type DeliveryCharge struct {
	USD    float64
	Points int
}

// applyDeliveryCharge 必须与交付/结算共用事务。先按租约抢占唯一结算权，再退给原付款人。
// 无账单时只在查询期限结束或没有请求号时使用报价，不把未知成本标记为免费。
func applyDeliveryCharge(tx *gorm.DB, lease, t *model.GenerationTask, bill *DeliveryCharge) error {
	state := model.DeliveryUnverified
	due := t.PointsFrozen
	fields := map[string]any{"delivery_next": 0, "delivery_object": ""}
	if bill != nil {
		if bill.Points < 0 || bill.USD < 0 || math.IsNaN(bill.USD) || math.IsInf(bill.USD, 0) || (bill.Points == 0) != (bill.USD == 0) {
			return model.ErrTaskStatus
		}
		fields["provider_cost_usd"] = bill.USD
		fields["provider_points"] = bill.Points
		due = min(due, bill.Points)
		state = model.DeliveryMatched
		if bill.Points > t.DeliveryPoints {
			state = model.DeliveryOverQuote
		}
	}
	fields["delivery_state"] = state
	fields["points_frozen"] = due
	fields["cost_points"] = due
	if err := model.UpdateDelivery(tx, lease, fields); err != nil {
		return err
	}
	if refund := t.PointsFrozen - due; refund > 0 {
		payer := t.PayerId
		if payer == 0 {
			payer = t.UserId
		}
		if _, err := model.GrantPoints(tx, payer, model.LotSourceRefund, refund, common.GetTimestamp()+model.LotTTLRefund, 0, t.Id,
			model.PointLogUnfreeze, model.PointsBizTask, t.TaskNo, "按实际生成费用退回预扣差额", 0); err != nil {
			return err
		}
	}
	t.PointsFrozen, t.CostPoints, t.DeliveryState = due, due, state
	return nil
}

// 结果可用即可交付。账单暂未写入时保留原预扣，团队额度继续占用，作者分成等最终结算再记。
func CompleteDelivery(task *model.GenerationTask, asset *model.Asset, bill *DeliveryCharge) error {
	if task.Status != model.TaskStatusRunning || task.DeliveryState != model.DeliveryStored {
		return model.ErrTaskStatus
	}
	return completeTask(task.Id, func(tx *gorm.DB, t *model.GenerationTask) error {
		if bill == nil && t.ProviderRequestId != "" {
			if err := model.UpdateDelivery(tx, task, map[string]any{
				"delivery_state": model.DeliveryAccounting, "delivery_next": common.GetTimestamp() + 10, "delivery_object": "",
			}); err != nil {
				return err
			}
			t.DeliveryState, t.CostPoints = model.DeliveryAccounting, 0
		} else if err := applyDeliveryCharge(tx, task, t, bill); err != nil {
			return err
		}
		if err := model.InsertGenerationAsset(tx, t, asset); err != nil {
			return err
		}
		return model.SetTaskSucceededTx(tx, task.Id, asset.Id, asset.Url, "", t.CostPoints)
	})
}

// SettleDelivered 只结算已交付的任务，不再创建资产、发奖励或启动下游任务。
func SettleDelivered(lease *model.GenerationTask, bill *DeliveryCharge) error {
	if lease.Status != model.TaskStatusSucceeded || lease.DeliveryState != model.DeliveryAccounting {
		return model.ErrTaskStatus
	}
	var t model.GenerationTask
	var usage *model.TaskUsage
	err := model.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=?", lease.Id).Take(&t).Error; err != nil {
			return err
		}
		if err := applyDeliveryCharge(tx, lease, &t, bill); err != nil {
			return err
		}
		var err error
		usage, err = settleTaskUsage(tx, &t)
		return err
	})
	if err == nil {
		recordSettlement(&t, usage)
	}
	return err
}
