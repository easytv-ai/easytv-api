package providers

import (
	"math"
	"strings"
	"testing"

	"easytv-api/model"
)

func gatewayPriceFactors(m gatewayPricingModel) string {
	m.Category = "Video"
	return buildGatewayModel(m, 1, false).PriceFactors
}

func TestParseBillingVideoFactors(t *testing.T) {
	expr := `tier("per_second", seconds * ((resolution("720") ? resolution_ratio("720", 1) : (resolution("1080") ? resolution_ratio("1080", 1.5) : 1))) * 50000 * (has_video_input() ? 1.2 : 1))`
	setupExpressionPricingSettings(t)
	got := gatewayPriceFactors(gatewayPricingModel{BillingMode: "tiered_expr", BillingExpr: expr})
	if got != `{"resolution":{"1080P":1.5,"720P":1},"video_input_ratio":1.2}` {
		t.Fatalf("factors = %s", got)
	}
}

func TestGatewayPriceFactorsTieredExpr(t *testing.T) {
	setupExpressionPricingSettings(t)
	got := gatewayPriceFactors(gatewayPricingModel{
		QuotaType:   0,
		BillingMode: "tiered_expr",
		BillingExpr: `tier("per_second", seconds * (resolution("480") ? resolution_ratio("480", 1) : (resolution("720") ? resolution_ratio("720", 2) : 1)) * 10000)`,
	})
	if got != `{"resolution":{"480P":0.5,"720P":1}}` {
		t.Fatalf("factors = %s", got)
	}
}

func TestWanPriceFactorsBillReferenceSeconds(t *testing.T) {
	setupExpressionPricingSettings(t)
	expr := `v2:tier("per_second", seconds * ((resolution("480p") ? resolution_ratio("480p", 1) : ((resolution("720p") ? resolution_ratio("720p", 2) : ((resolution("1080p") ? resolution_ratio("1080p", 4) : (1))))))) * 300000)`
	got := gatewayPriceFactors(gatewayPricingModel{
		Model:       "wan3.0-video",
		QuotaType:   0,
		BillingMode: "tiered_expr",
		BillingExpr: expr,
	})
	if got != `{"resolution":{"1080P":2,"480P":0.5,"720P":1},"video_input_bill_seconds":true}` {
		t.Fatalf("factors = %s", got)
	}
	seedance := gatewayPriceFactors(gatewayPricingModel{
		Model:       "seedance-2.5",
		QuotaType:   0,
		BillingMode: "tiered_expr",
		BillingExpr: `v2:tier("base", seconds * ((resolution("720p") ? resolution_ratio("720p", 1) : 1)) * (has_video_input() ? (1 + 5 / max(seconds, 0.001)) * ((resolution("720p") ? resolution_ratio("720p", 0.6) : 1)) : 1) * 13)`,
	})
	if strings.Contains(seedance, "video_input_bill_seconds") {
		t.Fatalf("seedance should keep its video factor, got %s", seedance)
	}
}

func TestParseBillingVideoFactorsDurationTerm(t *testing.T) {
	expr := `v2:tier("base", seconds * ((resolution("720p") ? resolution_ratio("720p", 1) : (resolution("1080p") ? resolution_ratio("1080p", 1.1) : 1))) * (has_video_input() ? (1 + 5 / max(seconds, 0.001)) * ((resolution("720p") ? resolution_ratio("720p", 0.608696) : 1)) : 1) * 46)`
	setupExpressionPricingSettings(t)
	raw := gatewayPriceFactors(gatewayPricingModel{BillingMode: "tiered_expr", BillingExpr: expr})
	f := (&model.ModelPrice{PriceFactors: raw}).ParsePriceFactors()
	if f == nil {
		t.Fatalf("missing price factors: %s", raw)
	}
	res, input, scalar, add := f.Resolution, f.VideoInput, f.VideoInputRatio, f.VideoInputAddSeconds
	if res["720P"] != 1 || res["1080P"] != 1.1 || add != 5 || scalar != 0 || math.Abs(input["720P"]-0.608696) > 1e-9 || input["1080P"] != 1 {
		t.Fatalf("res = %v input = %v scalar = %v add = %v", res, input, scalar, add)
	}
}

// 启动刷新：网关没给倍率时保留原值，不能把已有倍率清空。
func TestRefreshedPriceFactorsKeepsStoredWhenGatewayEmpty(t *testing.T) {
	manual := `{"manual":true,"image_quality":{"high":3}}`
	if next, changed := refreshedPriceFactors(manual, `{"resolution":{"1080P":2}}`); changed || next != manual {
		t.Fatal("刷新覆盖了手动设置的分档")
	}
	stored := `{"resolution":{"1080P":1.5}}`
	if next, changed := refreshedPriceFactors(stored, ""); changed || next != stored {
		t.Fatalf("empty gateway value: next=%q changed=%v", next, changed)
	}
	if next, changed := refreshedPriceFactors(stored, "  "); changed || next != stored {
		t.Fatalf("blank gateway value: next=%q changed=%v", next, changed)
	}
	if _, changed := refreshedPriceFactors(stored, stored); changed {
		t.Fatal("same value should not count as change")
	}
	if next, changed := refreshedPriceFactors(stored, `{"resolution":{"1080P":2}}`); !changed || next != `{"resolution":{"1080P":2}}` {
		t.Fatalf("new value: next=%q changed=%v", next, changed)
	}
	if next, changed := refreshedPriceFactors("", stored); !changed || next != stored {
		t.Fatalf("fill empty: next=%q changed=%v", next, changed)
	}
}
