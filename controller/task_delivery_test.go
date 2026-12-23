package controller

import (
	"easytv-api/model"
	"testing"
)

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
