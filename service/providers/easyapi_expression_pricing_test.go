package providers

import (
	"math"
	"strings"
	"testing"

	"easytv-api/model"
)

// setupExpressionPricingSettings 用内存缓存固定汇率/折扣，免 DB。
func setupExpressionPricingSettings(t *testing.T) {
	t.Helper()
	model.SetSettingCache("EasyAIPricingUsdRate", "7.3")
	model.SetSettingCache("EasyAIPricingPartnerDiscount", "1")
	model.SetSettingCache("EasyAIPricingTextInputTokens", "500")
	model.SetSettingCache("EasyAIPricingTextOutputTokens", "1000")
	model.SetSettingCache("EasyAIPricingImageTokens", "200")
	model.SetSettingCache("EasyAIPricingVideoTokensPerSecond", "12750")
	model.SetSettingCache("EasyAIPricingAudioOutputTokens", "1000")
	t.Cleanup(func() {
		for _, k := range []string{"EasyAIPricingUsdRate", "EasyAIPricingPartnerDiscount", "EasyAIPricingTextInputTokens", "EasyAIPricingTextOutputTokens", "EasyAIPricingImageTokens", "EasyAIPricingVideoTokensPerSecond", "EasyAIPricingAudioOutputTokens"} {
			model.SetSettingCache(k, "")
		}
	})
}

// TestExpressionPricingVideoV2 v2 人民币按秒表达式：720P 基准 15 积分/秒，480P×0.5、1080P×2。
func TestExpressionPricingVideoV2(t *testing.T) {
	setupExpressionPricingSettings(t)
	m := gatewayPricingModel{
		Model:       "wan3.0-video",
		BillingMode: "tiered_expr",
		BillingExpr: `v2:tier("per_second", seconds * ((resolution("480p") ? resolution_ratio("480p", 1) : ((resolution("720p") ? resolution_ratio("720p", 2) : ((resolution("1080p") ? resolution_ratio("1080p", 4) : (1))))))) * 300000)`,
	}
	points, factors, unit, basis, warn := buildExpressionPricing(m, 1, model.TaskTypeVideo)
	if warn != "" || unit != model.PriceUnitSecond {
		t.Fatalf("warn=%q unit=%q", warn, unit)
	}
	if math.Abs(points-15) > 1e-6 {
		t.Fatalf("base points = %v, want 15 (0.6 CNY / 0.04)", points)
	}
	if !strings.Contains(factors, `"480P":0.5`) || !strings.Contains(factors, `"1080P":2`) {
		t.Fatalf("factors = %s", factors)
	}
	if basis == "" {
		t.Fatal("basis missing")
	}
}

// TestExpressionPricingImageV1 v1 美元按张表达式：基准 1K 输出 ≈6.84 积分（ceil 7），输入图倍率 0.08、2K×2。
func TestExpressionPricingImageV1(t *testing.T) {
	setupExpressionPricingSettings(t)
	m := gatewayPricingModel{
		Model:       "qwen-image-3.0-pro",
		BillingMode: "tiered_expr",
		BillingExpr: `tier("image", fixed(0.002999) * image_input_count + fixed(0.037481) * image_output_count * (image_output_tier == 2 ? 2.000026680185 : 1))`,
	}
	points, factors, unit, _, warn := buildExpressionPricing(m, 1, model.TaskTypeImage)
	if warn != "" || unit != model.PriceUnitImage {
		t.Fatalf("warn=%q unit=%q", warn, unit)
	}
	if math.Abs(points-6.8402825) > 1e-4 {
		t.Fatalf("base points = %v, want ≈6.8403", points)
	}
	if ceilPoints(points) != 7 {
		t.Fatalf("ceil = %d, want 7", ceilPoints(points))
	}
	if !strings.Contains(factors, `"image_input_ratio":0.08`) || !strings.Contains(factors, `"2K":2`) {
		t.Fatalf("factors = %s", factors)
	}
}

// TestExpressionPricingTextV2 文本按量折成固定积分/次。
func TestExpressionPricingTextV2(t *testing.T) {
	setupExpressionPricingSettings(t)
	m := gatewayPricingModel{Model: "step-5", BillingMode: "tiered_expr", BillingExpr: `v2:tier("base", p * 7 + c * 20)`}
	points, factors, unit, _, warn := buildExpressionPricing(m, 1, model.TaskTypeText)
	if warn != "" || unit != model.PriceUnitCall || factors != "" {
		t.Fatalf("warn=%q unit=%q factors=%q", warn, unit, factors)
	}
	if math.Abs(points-0.5875) > 1e-6 || ceilPoints(points) != 1 {
		t.Fatalf("points = %v, want 0.5875 → 1", points)
	}
}

// TestExpressionPricingAudioPerSecond 音频统一积分/秒。
func TestExpressionPricingAudioPerSecond(t *testing.T) {
	setupExpressionPricingSettings(t)
	m := gatewayPricingModel{Model: "qwen-audio-3.0-tts-plus", BillingMode: "tiered_expr", BillingExpr: `v2:tier("speech", p * 140)`}
	points, _, unit, _, warn := buildExpressionPricing(m, 1, model.TaskTypeAudio)
	if warn != "" || unit != model.PriceUnitSecond {
		t.Fatalf("warn=%q unit=%q", warn, unit)
	}
	if ceilPoints(points) != 1 {
		t.Fatalf("points = %v, want ceil 1", points)
	}
}

// TestExpressionPricingUnsupported 无法求值的表达式不猜价格，返回警告。
func TestExpressionPricingUnsupported(t *testing.T) {
	setupExpressionPricingSettings(t)
	m := gatewayPricingModel{Model: "x", BillingMode: "tiered_expr", BillingExpr: `tier("x", unknown_var * 2)`}
	points, _, _, _, warn := buildExpressionPricing(m, 1, model.TaskTypeText)
	if warn == "" || points != 0 {
		t.Fatalf("unsupported should warn and zero points: points=%v warn=%q", points, warn)
	}
}

// TestSplitDurationFactor 从 5s/10s 两点分离常量与 1+N/秒 项。
func TestSplitDurationFactor(t *testing.T) {
	// r(s)=0.6*(1+5/s): r5=1.2, r10=0.9 → R=0.6, A=5
	scalar, add := splitDurationFactor(1.2, 0.9)
	if math.Abs(scalar-0.6) > 1e-6 || math.Abs(add-5) > 1e-6 {
		t.Fatalf("scalar=%v add=%v", scalar, add)
	}
	// 常量倍率
	scalar, add = splitDurationFactor(1.5, 1.5)
	if math.Abs(scalar-1.5) > 1e-6 || add != 0 {
		t.Fatalf("constant scalar=%v add=%v", scalar, add)
	}
}
