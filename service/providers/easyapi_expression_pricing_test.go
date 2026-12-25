package providers

import (
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"easytv-api/model"
	"easytv-api/service"
)

// setupExpressionPricingSettings 用内存缓存固定汇率/折扣，免 DB。
func setupExpressionPricingSettings(t *testing.T) {
	t.Helper()
	model.SetSettingCache("EasyAIPricingUsdRate", "7.3")
	model.SetSettingCache("EasyAIPricingPartnerDiscount", "0.81") // 遗留设置不应生效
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

func TestGatewayVideoUsesActivePricing(t *testing.T) {
	setupExpressionPricingSettings(t)
	m := gatewayPricingModel{
		Model: "sample-video", Category: "Video", QuotaType: 2, ModelRatio: 0.1,
		VideoRatios:          map[string]float64{"2k": 1, "768p": 2},
		VideoPerSecondRatios: map[string]float64{"720": 1, "1080p": 2},
		BillingMode:          "tiered_expr",
		BillingExpr:          `v2:tier("per_second", seconds * (has_video_input() ? (resolution("480p") ? 160000 : (resolution("768p") ? 300000 : 100000)) : (resolution("480") ? 200000 : (resolution("768p") ? 500000 : 200000))))`,
	}
	q := buildGatewayModel(m, 1, false)
	if q.Warning != "" || q.Resolutions != "480P,768P" || q.SuggestPoints != 5 ||
		q.PriceFactors != `{"resolution":{"480P":1,"768P":2.5},"video_input":{"480P":0.8,"768P":0.6}}` {
		t.Fatalf("absolute expression %+v", q)
	}
	m.BillingExpr = `v2:tier("per_second", seconds * (resolution("768p") ? 200000 : (resolution("480") ? 200000 : 200000)) * (has_video_input() ? (resolution("2K") ? 1.2 : 1) : 1))`
	q = buildGatewayModel(m, 1, false)
	if q.Resolutions != "480P,768P" || q.PriceFactors != `{"resolution":{"480P":1,"768P":1}}` {
		t.Fatalf("same price or input-only tier %+v", q)
	}
	m.BillingExpr = `v2:tier("per_second", seconds * 200000)`
	if q = buildGatewayModel(m, 1, false); q.Resolutions != "" || q.PriceFactors != "" {
		t.Fatalf("flat expression reused obsolete tiers %+v", q)
	}
	m.BillingMode = ""
	q = buildGatewayModel(m, 1, false)
	if q.Resolutions != "720P,1080P" || q.PriceFactors != `{"resolution":{"1080P":2,"720P":1}}` || q.SuggestPoints != 19 {
		t.Fatalf("per-second table %+v", q)
	}
	m.VideoPerSecondRatios = nil
	q = buildGatewayModel(m, 1, false)
	if q.Resolutions != "768P,2K" || q.PriceFactors != `{"resolution":{"2K":1,"768P":2}}` {
		t.Fatalf("legacy video table %+v", q)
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

func TestExpressionPricingTextV2(t *testing.T) {
	setupExpressionPricingSettings(t)
	m := gatewayPricingModel{Model: "step-5", BillingMode: "tiered_expr", BillingExpr: `v2:tier("base", p * 7 + c * 20)`}
	out := buildGatewayModel(m, 1, false)
	if out.Warning != "" || out.Unit != model.PriceUnitMillionTokens || out.TokenPricing == "" || out.SuggestPoints != 23 {
		t.Fatal(out)
	}
}

func TestExpressionPricingAudioPerMillionChars(t *testing.T) {
	setupExpressionPricingSettings(t)
	m := gatewayPricingModel{Model: "qwen-audio-3.0-tts-plus", BillingMode: "tiered_expr", BillingExpr: `v2:tier("speech", p * 140)`}
	points, _, unit, _, warn := buildExpressionPricing(m, 1, model.TaskTypeAudio)
	if warn != "" || unit != model.PriceUnitMillionChars {
		t.Fatalf("warn=%q unit=%q", warn, unit)
	}
	if ceilPoints(points) != 3500 {
		t.Fatalf("points = %v, want 3500", points)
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

func TestVideoImageSurcharges(t *testing.T) {
	setupExpressionPricingSettings(t)
	m := gatewayPricingModel{Category: "Video", BillingMode: "tiered_expr", ModelDiscount: new(0.8),
		BillingExpr: `v2:tier("per_second", seconds * (resolution("480p") ? 330000 : (resolution("768p") ? 500000 : 330000)) + (has_image_input() ? 500000 * media_count() : 0))`}
	q := buildGatewayModel(m, 1, false)
	p := model.ModelPrice{PriceFactors: q.PriceFactors}
	// 480P 每秒 7 分，768P 每秒 10 分。两档每张附加 0.50 × 0.8 / 0.04 = 10 分。
	for resolution, unit := range map[string]int{"480P": 7, "768P": 10} {
		for _, n := range []int{0, 1, 2} {
			got := model.ScalePoints(5*q.SuggestPoints, p.ChargeFactorForTask(resolution, 5, false, 0, n, false))
			if got != unit*5+n*10 {
				t.Fatalf("%s %d images: got %d, quote %+v", resolution, n, got, q)
			}
		}
	}
	m.BillingExpr = `v2:tier("base", seconds * 500000 * (has_video_input() ? 0.6 : (has_image_input() ? (1 + 1 / (24 * seconds)) : 1)))`
	q = buildGatewayModel(m, 1, false)
	p.PriceFactors = q.PriceFactors
	for video, want := range map[bool]int{false: 51, true: 30} {
		if got := model.ScalePoints(5*q.SuggestPoints, p.ChargeFactorForTask("", 5, video, 3, 1, false)); got != want {
			t.Fatalf("video %v: got %d, quote %+v", video, got, q)
		}
	}
}

func TestPublicDiscountPerResolution(t *testing.T) {
	setupExpressionPricingSettings(t)
	for _, tc := range []struct {
		name, expr, resolution string
		discount, yuan         float64
		base, tier             int
	}{
		{"minimax-h3", `v2:tier("per_second",seconds*(resolution("2k")?resolution_ratio("2k",1.6):(resolution("768p")?resolution_ratio("768p",1):1))*500000)`, "2K", .15, .075, 2, 3},
		{"minimax-h3-max", `v2:tier("per_second",seconds*(resolution("768p")?resolution_ratio("768p",1.515151515152):(resolution("480p")?resolution_ratio("480p",1):1))*330000)`, "768P", .8, .264, 7, 10},
		{"happywan", `v2:tier("per_second",seconds*(resolution("720p")?resolution_ratio("720p",2):(resolution("480p")?resolution_ratio("480p",1):1))*300000)`, "480P", .5, .30, 8, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := buildGatewayModel(gatewayPricingModel{Model: tc.name, Category: "Video", BillingMode: "tiered_expr", BillingExpr: tc.expr, ModelDiscount: &tc.discount}, 1, true)
			if q.Warning != "" || q.Discount != tc.discount || q.SuggestPoints != tc.base || q.PriceYuan != tc.yuan {
				t.Fatal(q)
			}
			p := model.ModelPrice{PriceFactors: q.PriceFactors}
			for _, sec := range []int{1, 4, 10} {
				if got := model.ScalePoints(sec*q.SuggestPoints, p.ChargeFactor(tc.resolution, sec, false, 0)); got != sec*tc.tier {
					t.Fatalf("%ds got %d, want %d: %s", sec, got, sec*tc.tier, q.PriceFactors)
				}
			}
		})
	}
}

func TestPublicDiscountExpression(t *testing.T) {
	setupExpressionPricingSettings(t)
	m := gatewayPricingModel{Category: "Text", BillingMode: "tiered_expr", BillingExpr: `tier("base",100000)`, ModelDiscount: new(0.4)}
	q := buildGatewayModel(m, 2, false)
	if q.SuggestPoints != 15 || q.PriceYuan != .584 || q.Warning != "" {
		t.Fatal(q)
	}
	for _, d := range []float64{0, -.1, 1.1} {
		m.ModelDiscount = &d
		q = buildGatewayModel(m, 1, false)
		if q.SuggestPoints != 0 || (d != 0 && q.Warning == "") {
			t.Fatal(q)
		}
	}
}

func TestAudioGatewaySync(t *testing.T) {
	setupExpressionPricingSettings(t)
	fields, ok := ParseGatewayParams([]byte(`{"audio":{"input":["text"],"output":["audio"],"properties":{"voice":{"type":"string"},"speed":{"type":"number"},"volume":{"type":"integer"},"sample_rate":{"type":"integer"}}}}`))
	if !ok || !fields.SpeechOnly || strings.Join(fields.AudioParams, ",") != "sample_rate,speed,voice,volume" {
		t.Fatalf("%+v", fields)
	}
	p := &model.ModelPrice{Model: "qwen-audio-3.0-tts-plus", Type: model.TaskTypeAudio, Unit: model.PriceUnitSecond, PointsPerUnit: 1, AutoPrice: new(true), Abilities: "transcribe,matting"}
	if next, known := audioSyncAbilities(p, []string{"audio-speech"}, fields); !known || next != "matting" {
		t.Fatal(next)
	}
	if next, known := audioSyncAbilities(&model.ModelPrice{Model: "custom"}, []string{"audio-transcriptions"}, GatewaySyncFields{}); !known || next != "transcribe" {
		t.Fatal(next)
	}
	m := gatewayPricingModel{Model: p.Model, Endpoints: []string{"audio-speech"}, BillingMode: "tiered_expr", BillingExpr: `v2:tier("speech", p * 140)`}
	quote := buildGatewayModel(m, 1, true)
	update := gatewayPriceChanges(p, quote)
	if update["points_per_unit"] != 3500 || update["unit"] != model.PriceUnitMillionChars {
		t.Fatalf("%+v %+v", quote, update)
	}
	p.AutoPrice = new(false)
	if len(gatewayPriceChanges(p, quote)) != 0 {
		t.Fatal("改写手工报价")
	}
	p.AutoPrice = new(true)
	p.MemberPointsPerUnit = 1
	if len(gatewayPriceChanges(p, quote)) != 0 {
		t.Fatal("会员价换错单位")
	}
	m.ModelDiscount = new(0.4)
	if q := buildGatewayModel(m, 0.5, true); q.SuggestPoints != 700 {
		t.Fatalf("折扣或分组倍率错误 %+v", q)
	}
	m = gatewayPricingModel{Model: "whisper-1", BillingMode: "tiered_expr", BillingExpr: `v2:tier("asr",seconds*1000)`}
	if q := buildGatewayModel(m, 1, true); q.SuggestPoints != 25000 || q.Unit != model.PriceUnitMillionSeconds || q.Type != model.TaskTypeAudio {
		t.Fatalf("%+v", q)
	}
	m.BillingExpr = `v2:tier("asr",ai * 40 + c * 5)`
	if q := buildGatewayModel(m, 1, true); q.Warning != "" || q.SuggestPoints <= 0 || q.Unit != model.PriceUnitMillionTokens || q.TokenPricing == "" {
		t.Fatalf("混合报价应按 token 结算而非猜测秒价 %+v", q)
	}
}

func TestTranscribeGatewayAudioFile(t *testing.T) {
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" || r.Method != http.MethodPost || r.FormValue("model") != "whisper-1" || r.FormValue("language") != "zh" || r.FormValue("timestamp_granularities[]") != "segment" {
			t.Error("转写请求未使用文件识别端点或缺少参数")
		}
		file, header, err := r.FormFile("file")
		if err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		file.Close()
		if header.Filename != "speech.m4a" {
			t.Error(header.Filename)
		}
		w.Write([]byte(`{"text":"你好","duration":8,"segments":[{"start":1,"end":3,"text":"你好"}]}`))
	}))
	defer gateway.Close()
	provider := NewEasyAPIProvider(gateway.URL, "", nil)
	if _, err := provider.Transcribe("qwen-audio-3.0-tts-plus", strings.NewReader("fixture"), "speech.m4a", "zh", false); err == nil {
		t.Fatal("合成模型不应发给转写端点")
	}
	result, err := provider.Transcribe("whisper-1", strings.NewReader("fixture"), "speech.m4a", "zh", false)
	if err != nil || result.Duration != 8 || !strings.Contains(service.BuildTranscriptSRT(result.Segments), "00:00:01,000 --> 00:00:03,000") {
		t.Fatalf("%+v %v", result, err)
	}
}
