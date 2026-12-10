package providers

import (
	"math"
	"strings"
	"testing"
)

func TestParseBillingVideoFactors(t *testing.T) {
	expr := `tier("per_second", seconds * ((resolution("720") ? resolution_ratio("720", 1) : (resolution("1080") ? resolution_ratio("1080", 1.5) : 1))) * 50000 * (has_video_input() ? 1.2 : 1))`
	res, input, scalar, add := parseBillingVideoFactors(expr)
	if res["720P"] != 1 || res["1080P"] != 1.5 {
		t.Fatalf("resolution = %v", res)
	}
	if len(input) != 0 || scalar != 1.2 || add != 0 {
		t.Fatalf("input = %v scalar = %v add = %v", input, scalar, add)
	}
	got := encodeRelativeFactors(res, input, scalar, add, false)
	if got != `{"resolution":{"1080P":1.5,"720P":1},"video_input_ratio":1.2}` {
		t.Fatalf("factors = %s", got)
	}
}

func TestGatewayPriceFactorsTieredExpr(t *testing.T) {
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
	res, input, scalar, add := parseBillingVideoFactors(expr)
	if res["720P"] != 1 || res["1080P"] != 1.1 || add != 5 || scalar != 0 || math.Abs(input["720P"]-0.608696) > 1e-9 {
		t.Fatalf("res = %v input = %v scalar = %v add = %v", res, input, scalar, add)
	}
}
