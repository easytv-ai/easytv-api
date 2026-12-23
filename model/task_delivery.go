package model

import (
	"easytv-api/common"
	"gorm.io/gorm"
)

const (
	DeliverySubmitting = "submitting"
	DeliveryWaiting    = "waiting"
	DeliveryConfirming = "confirming"
	DeliverySaving     = "saving"
	DeliveryStored     = "stored"
	DeliveryRejected   = "rejected"
	DeliveryUnknown    = "unknown"
	DeliveryMissed     = "undelivered"
	DeliveryBilled     = "billed"
	DeliveryFree       = "free"
	DeliveryAccounting = "accounting" // 结果已交付，等待消费日志
	DeliveryMatched    = "matched"
	DeliveryOverQuote  = "over_quote"
	DeliveryUnverified = "unverified" // 按原报价结算，仍需人工核对
)

// 先领取 pending，再向网关发一次请求。进程若在收到响应前退出，只能等待核对，不能重新提交。
func StartMediaDelivery(id int, usdRate float64) error {
	now := common.GetTimestamp()
	return transitTask(id, []string{TaskStatusPending}, map[string]any{
		"status": TaskStatusRunning, "started_at": now, "progress_at": now,
		"delivery_state": DeliverySubmitting, "delivery_tag": common.WorkerTag(),
		"delivery_usd_rate": usdRate, "delivery_until": now + 600, "delivery_next": now + 600, "delivery_points": gorm.Expr("points_frozen"),
	})
}

func DeliveryReviewQuery(q *gorm.DB) *gorm.DB {
	return q.Where(`(status = ? AND (delivery_state IN ? OR (delivery_state = ? AND provider_request_id <> '')))
		OR (status = ? AND delivery_state IN ?)`, TaskStatusFailed, []string{DeliveryBilled, DeliveryUnknown, DeliveryMissed}, DeliveryRejected,
		TaskStatusSucceeded, []string{DeliveryAccounting, DeliveryOverQuote, DeliveryUnverified})
}

func UpdateDelivery(tx *gorm.DB, t *GenerationTask, fields map[string]any) error {
	result := tx.Model(&GenerationTask{}).Where("id = ? AND status = ? AND delivery_next = ? AND delivery_state = ?", t.Id, t.Status, t.DeliveryNext, t.DeliveryState).Updates(fields)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrTaskStatus
	}
	return nil
}

// 只统计能按网关请求号确认的消费，未查到账单的任务单独计数。
type DeliveryReviewTotals struct {
	OverQuote int64   `json:"over_quote"`
	Billed    int64   `json:"billed"`
	Pending   int64   `json:"pending"`
	USD       float64 `json:"usd"`
}

func DeliveryTotals() (DeliveryReviewTotals, error) {
	var v DeliveryReviewTotals
	err := DeliveryReviewQuery(DB.Model(&GenerationTask{})).Select(`
		COUNT(CASE WHEN delivery_state = 'billed' THEN 1 END) AS billed,
		COUNT(CASE WHEN delivery_state = 'over_quote' THEN 1 END) AS over_quote,
		COUNT(CASE WHEN delivery_state NOT IN ('billed','over_quote') THEN 1 END) AS pending,
		COALESCE(SUM(CASE WHEN delivery_state = 'billed' THEN provider_cost_usd ELSE 0 END),0) AS usd`).Scan(&v).Error
	return v, err
}
