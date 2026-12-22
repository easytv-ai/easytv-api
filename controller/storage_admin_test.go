package controller

import (
	"encoding/json"
	"testing"

	"easytv-api/model"
)

// Older admin clients may still send storage_gb. Updating a price must not
// overwrite the capacity recorded with a historical plan.
func TestAdminPlanIgnoresLegacyStorage(t *testing.T) {
	var req planPayload
	if err := json.Unmarshal([]byte(`{"name":"Creator","concurrent":4,"storage_gb":999}`), &req); err != nil {
		t.Fatal(err)
	}
	fields, msg := req.fields()
	if _, ok := fields["storage_gb"]; ok || msg != "" {
		t.Fatalf("payload %+v: %s", fields, msg)
	}
	plan := model.MembershipPlan{StorageGb: 25}
	applyPlanFields(&plan, fields)
	if plan.StorageGb != 25 || plan.Concurrent != 4 || plan.Name != "Creator" {
		t.Fatalf("unexpected plan: %+v", plan)
	}
}
