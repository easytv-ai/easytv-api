package controller

import (
	"easytv-api/model"
	"testing"
)

func TestModelFreeAdminFields(t *testing.T) {
	on, quota := true, 200
	fields, msg := (&modelPricePayload{FreeEnabled: &on, DailyFreeQuota: &quota}).fields()
	if msg != "" || fields["free_enabled"] != true || fields["daily_free_quota"] != 200 {
		t.Fatal(fields, msg)
	}
	fields, msg = (&modelPricePayload{PointsPerUnit: &quota}).fields()
	for _, key := range []string{"free_enabled", "daily_free_quota"} {
		if _, ok := fields[key]; ok || msg != "" {
			t.Fatal(fields, msg)
		}
	}
	p := &model.ModelPrice{FreeEnabled: true, Type: "text", PointsPerUnit: 2}
	if modelPriceError(p) == "" {
		t.Fatal("missing quota")
	}
	p.DailyFreeQuota = 30
	if msg := modelPriceError(p); msg != "" {
		t.Fatal(msg)
	}
	p.Type = "image"
	if modelPriceError(p) == "" {
		t.Fatal("free image")
	}
	p.Type = "audio"
	p.Model = "qwen-tts"
	if msg := modelPriceError(p); msg != "" {
		t.Fatal(msg)
	}
	p.Model = "qwen-tts-realtime"
	if modelPriceError(p) == "" {
		t.Fatal("realtime")
	}
}
