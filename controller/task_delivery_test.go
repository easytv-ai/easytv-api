package controller

import (
	"easytv-api/model"
	"testing"
)

func TestTaskSettlementView(t *testing.T) {
	task := &model.GenerationTask{Type: "image", Status: model.TaskStatusSucceeded, DeliveryState: model.DeliveryAccounting, DeliveryPoints: 10, PointsFrozen: 10, ProviderPoints: 4, ProviderCostUSD: 0.02, DeliveryUSDRate: 7.3}
	view := taskView(task)
	if view["billing_pending"] != true || view["refunded_points"] != 0 {
		t.Fatal(view)
	}
	for _, k := range []string{"provider_points", "provider_cost_usd", "delivery_usd_rate", "provider_request_id"} {
		if _, ok := view[k]; ok {
			t.Fatal("internal billing field exposed", k)
		}
	}
	task.DeliveryState, task.CostPoints, task.PointsFrozen = model.DeliveryMatched, 4, 4
	view = taskView(task)
	if view["billing_pending"] != false || view["refunded_points"] != 6 || view["cost_points"] != 4 {
		t.Fatal(view)
	}
	task.Status, task.DeliveryState, task.CostPoints, task.PointsFrozen = model.TaskStatusFailed, model.DeliveryBilled, 0, 0
	if taskView(task)["refunded_points"] != 10 {
		t.Fatal("provider charge changed refund")
	}
}

func TestTaskDeliveryView(t *testing.T) {
	task := &model.GenerationTask{Type: "video", Status: "running", DeliveryState: model.DeliveryStored, ProviderTaskId: "job", ProviderRequestId: "request", DeliveryObject: "private"}
	view := taskView(task)
	if view["delivery_phase"] != "saving" {
		t.Fatal(view)
	}
	for _, key := range []string{"provider_task_id", "provider_request_id", "delivery_object", "provider_cost_usd"} {
		if _, ok := view[key]; ok {
			t.Fatal(key)
		}
	}
	task.DeliveryState = model.DeliveryConfirming
	if deliveryPhase(task) != "confirming" {
		t.Fatal("missing pending confirmation")
	}
	task.Status = "failed"
	task.ErrorMsg = "保存生成结果失败：oss put failed: Put https://example.test/private"
	if taskView(task)["error_msg"] == task.ErrorMsg || deliveryPhase(task) != "" {
		t.Fatal("storage details leaked")
	}
}
