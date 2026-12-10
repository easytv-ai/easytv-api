package providers

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/pkg/billingexpr"
	"easytv-api/setting"
)

// ===== 网关模型 / 定价拉取（管理端 /admin/gateway/fetch-models 用）=====
//
// 网关报价有两种口径：
//   - 旧字段（无 billing_expr）：全部美元。quota_type 0 按量 model_ratio 为 token 倍率
//     （1 倍率 = 2 美元/百万 token）；1 按次 model_price 美元/次；2 按秒 model_ratio 美元/秒。
//   - 新表达式（billing_mode=tiered_expr）：v1: 系数为美元/1M，v2: 系数为人民币/1M；
//     fixed() 为按次单价。导入时用真实表达式求值折成 EasyTV 参数分档，不再用正则猜。
//
// 积分换算（2026-12-02 新口径，无毛利系数、无附加积分）：
//   成本(人民币) / 0.04 向上取整。v1 先 ×USD汇率 折人民币，v2 已是人民币。
//   合作折扣 partner_discount 与分组倍率 group_ratio 计入。

// pointsPriceCNY 每积分的基础价格（人民币）。
const pointsPriceCNY = 0.04

// usdPerRatioToken 1 倍率 = 2 美元 / 百万 token。
const usdPerRatioToken = 2.0 / 1_000_000

// GatewayModel 从网关拉取的单个模型（/pricing 与 /v1/models 合并后的视图）。
type GatewayModel struct {
	Model         string   `json:"model"`                    // 模型标识
	Label         string   `json:"label"`                    // 展示名
	Category      string   `json:"category"`                 // 网关侧分类
	Endpoints     []string `json:"supported_endpoint_types"` // 支持端点
	QuotaType     int      `json:"quota_type"`               // 0 按量 1 按次 2 按秒
	Type          string   `json:"type"`                     // 推断的任务类型 text / image / video / audio
	Unit          string   `json:"unit"`                     // 建议计价单位 call / image / second
	Ratio         float64  `json:"ratio"`                    // 网关原始倍率 / 单价
	Discount      float64  `json:"discount"`                 // 计入的合作折扣，1 = 无折扣
	CostUsd       float64  `json:"cost_usd"`                 // 每计价单位成本（美元）
	PriceYuan     float64  `json:"price_yuan"`               // 每计价单位成本（元）
	SuggestPoints int      `json:"suggest_points"`           // 建议积分 = ceil(人民币成本 / 0.04)；未定价 0
	Estimate      string   `json:"estimate"`                 // 折算依据说明
	Resolutions   string   `json:"resolutions"`              // 视频模型支持的分辨率（逗号分隔，从网关分辨率倍率表推出；非视频为空）
	PriceFactors  string   `json:"price_factors"`            // 相对基准档的分辨率 / 参考视频 / 图片分档倍率（JSON）；空串表示不区分
	BillingExpr   string   `json:"billing_expr"`             // 网关原始计费表达式（v1/v2），供管理端展示与审计
	Warning       string   `json:"warning"`                  // 表达式无法自动换算时的提示（非空则建议积分为 0，需手填）
	Existing      bool     `json:"existing"`                 // 是否已在 model_price 表
}

// gatewayPricingModel /pricing 的单条模型（只取需要的字段）。
type gatewayPricingModel struct {
	Model                     string             `json:"model_name"`
	Description               string             `json:"description"`
	Category                  string             `json:"category"`
	QuotaType                 int                `json:"quota_type"`
	ModelRatio                float64            `json:"model_ratio"`
	ModelPrice                float64            `json:"model_price"`
	CompletionRatio           float64            `json:"completion_ratio"`
	VideoPerSecondRatio       float64            `json:"video_per_second_ratio"`
	VideoRatios               map[string]float64 `json:"video_ratios"`
	VideoPerSecondRatios      map[string]float64 `json:"video_per_second_ratios"`
	VideoInputRatio           float64            `json:"video_input_ratio"`
	VideoInputPerSecondRatio  float64            `json:"video_input_per_second_ratio"`
	VideoInputRatios          map[string]float64 `json:"video_input_ratios"`
	VideoInputPerSecondRatios map[string]float64 `json:"video_input_per_second_ratios"`
	BillingMode               string             `json:"billing_mode"`
	BillingExpr               string             `json:"billing_expr"`
	Endpoints                 []string           `json:"supported_endpoint_types"`
}

// gatewayPricingResp /pricing 响应。
type gatewayPricingResp struct {
	Success     bool                  `json:"success"`
	Data        []gatewayPricingModel `json:"data"`
	GroupRatio  map[string]float64    `json:"group_ratio"`
	UsableGroup map[string]string     `json:"usable_group"`
}

// gatewayModelsResp /v1/models 响应（fallback，无定价）。
type gatewayModelsResp struct {
	Data []struct {
		Id        string   `json:"id"`
		Endpoints []string `json:"supported_endpoint_types"`
	} `json:"data"`
}

// FetchGatewayModels 从网关拉取模型列表与定价。
// 优先 GET /pricing（含定价）；失败或为空时 fallback 到 /v1/models（无定价，仅枚举）。
func FetchGatewayModels(baseUrl, apiKey string) ([]GatewayModel, error) {
	if apiKey == "" {
		return nil, errors.New("网关令牌未配置（EasyAPIGatewayKey 为空）")
	}
	models, err := fetchPricingModels(baseUrl, apiKey)
	if err != nil || len(models) == 0 {
		if err != nil {
			common.SysLog("fetch gateway pricing failed, fallback to /v1/models: " + err.Error())
		}
		return fetchPlainModels(baseUrl, apiKey)
	}
	return models, nil
}

func gatewayGet(baseUrl, path, apiKey string) ([]byte, error) {
	return gatewayGetLang(baseUrl, path, apiKey, "")
}

// gatewayGetLang 同 gatewayGet，额外带上 Accept-Language（网关据此本地化 description / tags / category）。
func gatewayGetLang(baseUrl, path, apiKey, lang string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(baseUrl, "/")+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	if strings.TrimSpace(lang) != "" {
		req.Header.Set("Accept-Language", lang)
	}
	res, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 400 {
		return nil, fmt.Errorf("网关 %d：%s", res.StatusCode, gatewayErrorMessage(data))
	}
	return data, nil
}

func fetchPricingModels(baseUrl, apiKey string) ([]GatewayModel, error) {
	// 定价接口可能不在调用域名上（setting EasyAPIGatewayPricingBaseUrl），留空才用网关地址
	if v := strings.TrimSpace(setting.GetSettingString(setting.EasyAPIGatewayPricingBaseUrl)); v != "" {
		baseUrl = strings.TrimRight(v, "/")
	}
	data, err := gatewayGet(baseUrl, setting.GetGatewayPricingPath(), apiKey)
	if err != nil {
		return nil, err
	}
	var body gatewayPricingResp
	if err := json.Unmarshal(data, &body); err != nil {
		return nil, err
	}
	groupRatio := defaultGroupRatio(body)
	existing := modelPriceExistingMap()
	list := make([]GatewayModel, 0, len(body.Data))
	for _, m := range body.Data {
		list = append(list, buildGatewayModel(m, groupRatio, existing[m.Model]))
	}
	return list, nil
}

// buildGatewayModel 把网关报价折算成建议积分视图。
// 有 billing_expr 时走真实表达式求值（v1/v2 货币口径 + 参数分档）；否则走旧倍率字段。
func buildGatewayModel(m gatewayPricingModel, groupRatio float64, existing bool) GatewayModel {
	est := estimateGatewayCost(m, groupRatio)
	raw := m.ModelRatio
	if m.QuotaType == 1 {
		raw = m.ModelPrice
	}
	out := GatewayModel{
		Model:       m.Model,
		Label:       firstNonEmpty(m.Description, m.Model),
		Category:    m.Category,
		Endpoints:   m.Endpoints,
		QuotaType:   m.QuotaType,
		Type:        est.typ,
		Unit:        est.unit,
		Ratio:       raw,
		Discount:    est.discount,
		Resolutions: gatewayResolutions(est.typ, m),
		Existing:    existing,
	}
	if strings.EqualFold(strings.TrimSpace(m.BillingMode), "tiered_expr") && strings.TrimSpace(m.BillingExpr) != "" {
		points, factors, unit, basis, warn := buildExpressionPricing(m, groupRatio, est.typ)
		out.BillingExpr = m.BillingExpr
		out.Estimate = basis
		out.Warning = warn
		out.PriceFactors = factors
		if unit != "" {
			out.Unit = unit
		}
		if warn == "" && points > 0 {
			out.SuggestPoints = ceilPoints(points)
			out.PriceYuan = roundTo(points*pointsPriceCNY, 4)
			out.CostUsd = roundTo(points*pointsPriceCNY/setting.GetPricingUsdRate(), 6)
		}
		return out
	}
	yuan := est.usd * setting.GetPricingUsdRate()
	out.CostUsd = roundTo(est.usd, 6)
	out.PriceYuan = roundTo(yuan, 4)
	out.SuggestPoints = SuggestPoints(yuan)
	out.Estimate = est.basis
	out.PriceFactors = gatewayPriceFactors(m)
	return out
}

// defaultGroupRatio 当前令牌可用分组的倍率（缺省 default，缺失按 1）。
func defaultGroupRatio(body gatewayPricingResp) float64 {
	name := "default"
	if g, ok := body.UsableGroup["default"]; ok && g != "" {
		name = g
	}
	if r, ok := body.GroupRatio[name]; ok && r > 0 {
		return r
	}
	return 1
}

type gatewayCost struct {
	typ, unit, basis string
	usd, discount    float64
}

// estimateGatewayCost 按 quota_type 与任务类型把网关报价折算成「每计价单位的美元成本」。
func estimateGatewayCost(m gatewayPricingModel, groupRatio float64) gatewayCost {
	out := gatewayCost{typ: inferGatewayType(m.Category, m.Endpoints, m.Model), discount: setting.GetPricingPartnerDiscount()}
	est := setting.GetPricingEstimate()
	switch m.QuotaType {
	case 1: // 按次：model_price 美元 / 次
		out.usd = m.ModelPrice
		out.unit = model.PriceUnitCall
		out.basis = fmt.Sprintf("按次 $%.4g/次", m.ModelPrice)
		switch out.typ {
		case model.TaskTypeImage:
			out.unit = model.PriceUnitImage
		case model.TaskTypeVideo:
			ratios := m.VideoPerSecondRatios
			if len(ratios) == 0 {
				ratios = m.VideoRatios
			}
			if base, key := resolutionBase(ratios); key != "" {
				out.usd *= base
				out.basis += fmt.Sprintf(" × %s 倍率 %.4g", key, base)
			}
		}
	case 2: // 按秒：model_ratio 美元 / 秒 × 分辨率倍率
		out.unit = model.PriceUnitSecond
		out.usd = m.ModelRatio
		out.basis = fmt.Sprintf("按秒 $%.4g/秒", m.ModelRatio)
		if m.VideoPerSecondRatio > 0 {
			out.usd *= m.VideoPerSecondRatio
			out.basis += fmt.Sprintf(" × 倍率 %.4g", m.VideoPerSecondRatio)
		} else if base, key := resolutionBase(m.VideoPerSecondRatios); key != "" {
			out.usd *= base
			out.basis += fmt.Sprintf(" × %s 倍率 %.4g", key, base)
		}
	default: // 按量：token 倍率折成 次 / 张 / 秒
		cr := m.CompletionRatio
		if cr <= 0 {
			cr = 1
		}
		perToken := m.ModelRatio * usdPerRatioToken
		perMillion := m.ModelRatio * 2
		switch out.typ {
		case model.TaskTypeVideo:
			out.unit = model.PriceUnitSecond
			out.usd = perToken * est.VideoTokensPerSecond
			out.basis = fmt.Sprintf("按量 $%.4g/百万 token，按 %.0f token/秒估算（按 seedance 实际扣费校准）", perMillion, est.VideoTokensPerSecond)
			if base, key := resolutionBase(m.VideoRatios); key != "" && base != 1 {
				out.usd *= base
				out.basis += fmt.Sprintf(" × %s 倍率 %.4g", key, base)
			}
		case model.TaskTypeImage:
			out.unit = model.PriceUnitImage
			out.usd = perToken * (est.ImageInputTokens + est.ImageTokens*cr)
			out.basis = fmt.Sprintf("按量 输入 $%.4g/百万 token、输出 ×%.4g，按每张 %.0f 输出 token 估算", perMillion, cr, est.ImageTokens)
		case model.TaskTypeAudio:
			out.unit = model.PriceUnitCall
			out.usd = perToken * (est.AudioInputTokens + est.AudioOutputTokens*cr)
			out.basis = fmt.Sprintf("按量 输入 $%.4g/百万 token、输出 ×%.4g，按每次 %.0f 输出 token 估算", perMillion, cr, est.AudioOutputTokens)
		default:
			out.unit = model.PriceUnitCall
			out.usd = perToken * (est.TextInputTokens + est.TextOutputTokens*cr)
			out.basis = fmt.Sprintf("按量 输入 $%.4g/百万 token、输出 ×%.4g，按每次 %.0f 输入 + %.0f 输出 token 估算", perMillion, cr, est.TextInputTokens, est.TextOutputTokens)
		}
	}
	if out.discount > 0 && out.discount < 1 {
		out.usd *= out.discount
		out.basis += fmt.Sprintf("，合作折扣 %.3g", out.discount)
	}
	if groupRatio > 0 && groupRatio != 1 {
		out.usd *= groupRatio
		out.basis += fmt.Sprintf("，分组倍率 %.4g", groupRatio)
	}
	return out
}

// inferGatewayType 由网关分类 / 端点 / 模型名推断任务类型。
func inferGatewayType(category string, endpoints []string, modelName string) string {
	cat := strings.ToLower(strings.TrimSpace(category))
	eps := strings.ToLower(strings.Join(endpoints, ","))
	name := strings.ToLower(modelName)
	switch {
	case cat == "video" || strings.Contains(eps, "video"):
		return model.TaskTypeVideo
	case cat == "image" || strings.Contains(eps, "image"):
		return model.TaskTypeImage
	case cat == "audio" || strings.Contains(eps, "tts") || strings.Contains(eps, "speech") || strings.Contains(eps, "audio"):
		return model.TaskTypeAudio
	case cat != "":
		return model.TaskTypeText
	}
	// 网关未标分类：按模型名兜底
	switch {
	case strings.Contains(name, "video") || strings.Contains(name, "t2v") || strings.Contains(name, "i2v") || strings.Contains(name, "r2v"):
		return model.TaskTypeVideo
	case strings.Contains(name, "image") || strings.Contains(name, "seedream") || strings.Contains(name, "flux"):
		return model.TaskTypeImage
	case strings.Contains(name, "tts") || strings.Contains(name, "speech"):
		return model.TaskTypeAudio
	}
	return model.TaskTypeText
}

// resolutionBase 分辨率倍率表取基准档：优先 720p，否则取最小值；空表返回 (1, "")。
// resolutionOrder 分辨率排序权重（小在前）；不认识的排最后，按字面排。
var resolutionOrder = map[string]int{"360P": 1, "480P": 2, "512P": 3, "540P": 4, "720P": 5, "768P": 6, "1080P": 7, "2K": 8, "4K": 9}

// normalizeGatewayResolution 网关分辨率键（"720"/"720p"/"1080P"/"2k"）→ 统一成 "720P" / "2K"；认不出返回空。
func normalizeGatewayResolution(key string) string {
	return model.NormalizePriceResolution(key)
}

// gatewayResolutions 视频模型支持的分辨率：网关的分辨率倍率表（video_ratios / video_per_second_ratios）
// 的键就是可选档位，去重排序后给管理端导入，省去人工录入。
func gatewayResolutions(taskType string, m gatewayPricingModel) string {
	if taskType != model.TaskTypeVideo {
		return ""
	}
	seen := map[string]bool{}
	list := []string{}
	for _, ratios := range []map[string]float64{m.VideoPerSecondRatios, m.VideoRatios} {
		for key := range ratios {
			v := normalizeGatewayResolution(key)
			if v == "" || seen[v] {
				continue
			}
			seen[v] = true
			list = append(list, v)
		}
	}
	// 新表达式模型的分辨率档写在 billing_expr 里，旧倍率表为空时从表达式收集。
	if len(list) == 0 && strings.TrimSpace(m.BillingExpr) != "" {
		for _, key := range expressionResolutionKeys(m) {
			v := normalizeGatewayResolution(key)
			if v == "" || seen[v] {
				continue
			}
			seen[v] = true
			list = append(list, v)
		}
	}
	sort.Slice(list, func(i, j int) bool {
		oi, oj := resolutionOrder[list[i]], resolutionOrder[list[j]]
		if oi != oj {
			if oi == 0 || oj == 0 {
				return oj == 0
			}
			return oi < oj
		}
		return list[i] < list[j]
	})
	return strings.Join(list, ",")
}

func resolutionBase(mp map[string]float64) (float64, string) {
	if len(mp) == 0 {
		return 1, ""
	}
	for k, v := range mp {
		if v > 0 && strings.Contains(k, "720") {
			return v, k
		}
	}
	minKey, minVal, found := "", 0.0, false
	for k, v := range mp {
		if v <= 0 {
			continue
		}
		if !found || v < minVal || (v == minVal && k < minKey) {
			minKey, minVal, found = k, v, true
		}
	}
	if !found {
		return 1, ""
	}
	return minVal, minKey
}

// SuggestPoints 成本（人民币）/ 0.04 向上取整；未定价返回 0。无毛利系数、无附加积分。
func SuggestPoints(yuan float64) int {
	return ceilPoints(yuan / pointsPriceCNY)
}

// ceilPoints 正数向上取整（容忍浮点尾差），非正/非法返回 0。
func ceilPoints(v float64) int {
	if v <= 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return int(math.Ceil(v - 1e-9))
}

// pricingSampleTime 导入求值的固定时刻：北京周二凌晨（非节假日、非高峰），
// 让含 workday/hour 的表达式折成稳定的基准价，不随导入当天时段漂移。
var pricingSampleTime = time.Date(2026, 1, 5, 19, 0, 0, 0, time.UTC)

// expressionPoints 求值网关表达式并折成积分（未取整）。
// v1 系数为美元/1M，先 ×汇率；v2 已是人民币/1M。再 /0.04、乘合作折扣与分组倍率。
func expressionPoints(expr string, params billingexpr.TokenParams, request billingexpr.RequestInput, groupRatio float64) (float64, error) {
	out, _, err := billingexpr.RunExprWithRequestAt(expr, params, request, pricingSampleTime)
	if err != nil {
		return 0, err
	}
	version, _ := billingexpr.ParseExprVersion(expr)
	rate := 1.0
	if version == billingexpr.DefaultExprVersion {
		rate = setting.GetPricingUsdRate()
	}
	factor := rate / pointsPriceCNY * setting.GetPricingPartnerDiscount()
	if groupRatio > 0 {
		factor *= groupRatio
	}
	return out / 1_000_000 * factor, nil
}

// buildExpressionPricing 把网关表达式求值成 EasyTV 参数分档。
// 返回：基准积分（未取整）、分档 JSON、计价单位、依据说明、警告（非空=不可自动换算）。
func buildExpressionPricing(m gatewayPricingModel, groupRatio float64, typ string) (points float64, factors, unit, basis, warn string) {
	switch typ {
	case model.TaskTypeImage:
		return buildImageExpressionPricing(m, groupRatio)
	case model.TaskTypeVideo:
		return buildVideoExpressionPricing(m, groupRatio)
	case model.TaskTypeAudio:
		return buildAudioExpressionPricing(m, groupRatio)
	default:
		return buildTextExpressionPricing(m, groupRatio)
	}
}

func buildTextExpressionPricing(m gatewayPricingModel, groupRatio float64) (float64, string, string, string, string) {
	est := setting.GetPricingEstimate()
	params := billingexpr.TokenParams{P: est.TextInputTokens, C: est.TextOutputTokens, ImageCount: 1}
	p, err := expressionPoints(m.BillingExpr, params, billingexpr.RequestInput{}, groupRatio)
	if err != nil {
		return 0, "", model.PriceUnitCall, "", "表达式无法自动换算：" + err.Error()
	}
	basis := fmt.Sprintf("表达式按 %.0f 输入 + %.0f 输出 token 估算（固定积分/次）", est.TextInputTokens, est.TextOutputTokens)
	return p, "", model.PriceUnitCall, basis, ""
}

func buildImageExpressionPricing(m gatewayPricingModel, groupRatio float64) (float64, string, string, string, string) {
	baseReq := billingexpr.RequestInput{Video: &billingexpr.VideoInput{
		ImageCount: 1, OutputImageCount: 1, OutputImageType: "1k", OutputWidth: 1024, OutputHeight: 1024,
	}}
	base, err := expressionPoints(m.BillingExpr, billingexpr.TokenParams{ImageCount: 1}, baseReq, groupRatio)
	if err != nil || base <= 0 {
		return 0, "", model.PriceUnitImage, "", "图片表达式无法自动换算"
	}
	doc := model.PriceFactorTable{}
	// 输入图片数量倍率：多带一张输入图相对基准输出价的增量。
	inReq := billingexpr.RequestInput{Video: &billingexpr.VideoInput{
		ImageCount: 1, OutputImageCount: 1, OutputImageType: "1k", OutputWidth: 1024, OutputHeight: 1024,
		InputImageCount: 1, InputImageType: "1k", HasImageInput: true,
	}}
	if in, err := expressionPoints(m.BillingExpr, billingexpr.TokenParams{ImageCount: 1}, inReq, groupRatio); err == nil && in > base {
		doc.ImageInputRatio = roundTo((in-base)/base, 6)
	}
	// 输出 2K 档倍率。
	tierReq := billingexpr.RequestInput{Video: &billingexpr.VideoInput{
		ImageCount: 1, OutputImageCount: 1, OutputImageType: "2k", OutputWidth: 2048, OutputHeight: 2048,
	}}
	if t2, err := expressionPoints(m.BillingExpr, billingexpr.TokenParams{ImageCount: 1}, tierReq, groupRatio); err == nil && t2 > 0 && math.Abs(t2/base-1) >= 1e-6 {
		doc.ImageOutputTier = map[string]float64{"1K": 1, "2K": roundTo(t2/base, 6)}
	}
	raw, _ := json.Marshal(doc)
	factors := string(raw)
	if factors == "{}" {
		factors = ""
	}
	return base, factors, model.PriceUnitImage, "表达式按 1 张 1K 输出图估算；输入图/2K 档按倍率", ""
}

func buildVideoExpressionPricing(m gatewayPricingModel, groupRatio float64) (float64, string, string, string, string) {
	resKeys := expressionResolutionKeys(m)
	baseKey := pickBaseResolution(resKeys)
	eval := func(res string, sec float64, video bool, image bool, audio bool) (float64, error) {
		req := billingexpr.RequestInput{Video: &billingexpr.VideoInput{
			Seconds: sec, Resolution: res, HasVideoInput: video, HasImageInput: image, HasAudioOutput: audio,
			ConfiguredResolutionTiers: resKeys,
		}}
		return expressionPoints(m.BillingExpr, billingexpr.TokenParams{ImageCount: 1}, req, groupRatio)
	}
	base, err := eval(baseKey, 1, false, false, false)
	if err != nil || base <= 0 {
		return 0, "", model.PriceUnitSecond, "", "视频表达式无法自动换算"
	}
	doc := model.PriceFactorTable{}
	if len(resKeys) > 0 {
		doc.Resolution = map[string]float64{}
		for _, key := range resKeys {
			p, err := eval(key, 1, false, false, false)
			if err != nil || p <= 0 {
				continue
			}
			rel := p / base
			if math.Abs(rel-1) < 1e-6 {
				rel = 1
			}
			doc.Resolution[model.NormalizePriceResolution(key)] = roundTo(rel, 6)
		}
		if !ratioMapMatters(doc.Resolution) {
			doc.Resolution = nil
		}
	}
	// 参考视频倍率（可能含 1+N/秒 项）：与同秒数无输入基准相除，再用 5s/10s 两点分离常量与时长项。
	base5, e5 := eval(baseKey, 5, false, false, false)
	base10, e10 := eval(baseKey, 10, false, false, false)
	if e5 == nil && e10 == nil && base5 > 0 && base10 > 0 {
		if r5, err := eval(baseKey, 5, true, false, false); err == nil && r5 > 0 {
			if r10, err := eval(baseKey, 10, true, false, false); err == nil && r10 > 0 {
				scalar, add := splitDurationFactor(r5/base5, r10/base10)
				if scalar > 0 && math.Abs(scalar-1) >= 1e-6 {
					doc.VideoInputRatio = roundTo(scalar, 6)
				}
				if add > 0 {
					doc.VideoInputAddSeconds = roundTo(add, 6)
				}
			}
		}
		// 参考图倍率。
		if r5, err := eval(baseKey, 5, false, true, false); err == nil && r5 > 0 {
			if r10, err := eval(baseKey, 10, false, true, false); err == nil && r10 > 0 {
				scalar, add := splitDurationFactor(r5/base5, r10/base10)
				if scalar > 0 && math.Abs(scalar-1) >= 1e-6 {
					doc.ReferenceImageRatio = roundTo(scalar, 6)
				}
				if add > 0 {
					doc.ReferenceImageAddSeconds = roundTo(add, 6)
				}
			}
		}
		// 输出音频倍率。
		if a, err := eval(baseKey, 5, false, false, true); err == nil && a > 0 && math.Abs(a/base5-1) >= 1e-6 {
			doc.AudioOutputRatio = roundTo(a/base5, 6)
		}
	}
	raw, _ := json.Marshal(doc)
	factors := string(raw)
	if factors == "{}" {
		factors = ""
	}
	return base, factors, model.PriceUnitSecond, "表达式按 1 秒基准档估算；分辨率/参考视频/参考图/音频按倍率", ""
}

func buildAudioExpressionPricing(m gatewayPricingModel, groupRatio float64) (float64, string, string, string, string) {
	// 统一按音频秒：标准化 1 秒用量向量。realtime 含输入/输出音频 token，TTS 按每秒约 4 字。
	realtime := strings.Contains(strings.ToLower(m.Model), "realtime")
	params := billingexpr.TokenParams{ImageCount: 1}
	video := &billingexpr.VideoInput{Seconds: 1}
	if realtime {
		params.P, params.AI, params.C, params.AO = 25, 50, 25, 50
		video.HasAudioInput, video.HasAudioOutput = true, true
	} else {
		params.P = 4
	}
	p, err := expressionPoints(m.BillingExpr, params, billingexpr.RequestInput{Video: video}, groupRatio)
	if err != nil || p <= 0 {
		return 0, "", model.PriceUnitSecond, "", "音频表达式无法自动换算"
	}
	return p, "", model.PriceUnitSecond, "表达式按 1 秒音频估算（统一积分/秒）", ""
}

// splitDurationFactor 从 r(5)/r(10) 两点分离 r(s)=R*(1+A/s) 的常量 R 与时长项 A。
// 若两点近似相等则视为常量倍率（A=0）。
func splitDurationFactor(r5, r10 float64) (scalar, add float64) {
	if math.Abs(r5-r10) < 1e-6 {
		return r5, 0
	}
	RA := 10 * (r5 - r10) // r5-r10 = RA*(1/5-1/10)=RA/10
	R := r10 - RA/10
	if R <= 0 {
		return r5, 0
	}
	return R, RA / R
}

// expressionResolutionKeys 从表达式里收集分辨率档位（去重、排序）。
func expressionResolutionKeys(m gatewayPricingModel) []string {
	res, _, _, _ := parseBillingVideoFactors(m.BillingExpr)
	keys := make([]string, 0, len(res))
	for k := range res {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		oi, oj := resolutionOrder[keys[i]], resolutionOrder[keys[j]]
		if oi != oj {
			if oi == 0 || oj == 0 {
				return oj == 0
			}
			return oi < oj
		}
		return keys[i] < keys[j]
	})
	return keys
}

func pickBaseResolution(keys []string) string {
	for _, k := range keys {
		if strings.Contains(strings.ToLower(k), "720") {
			return k
		}
	}
	if len(keys) > 0 {
		return keys[0]
	}
	return "720p"
}

func fetchPlainModels(baseUrl, apiKey string) ([]GatewayModel, error) {
	data, err := gatewayGet(baseUrl, "/v1/models", apiKey)
	if err != nil {
		return nil, err
	}
	var body gatewayModelsResp
	if err := json.Unmarshal(data, &body); err != nil {
		return nil, err
	}
	existing := modelPriceExistingMap()
	list := make([]GatewayModel, 0, len(body.Data))
	for _, m := range body.Data {
		typ := inferGatewayType("", m.Endpoints, m.Id)
		list = append(list, GatewayModel{
			Model:     m.Id,
			Label:     m.Id,
			Endpoints: m.Endpoints,
			Type:      typ,
			Unit:      defaultUnitForType(typ),
			Discount:  1,
			Estimate:  "网关未提供定价",
			Existing:  existing[m.Id],
		})
	}
	return list, nil
}

func defaultUnitForType(typ string) string {
	switch typ {
	case model.TaskTypeVideo:
		return model.PriceUnitSecond
	case model.TaskTypeImage:
		return model.PriceUnitImage
	}
	return model.PriceUnitCall
}

func modelPriceExistingMap() map[string]bool {
	existing := map[string]bool{}
	prices, _ := model.GetModelPrices(true)
	for _, p := range prices {
		existing[p.Model] = true
	}
	return existing
}

func roundTo(v float64, digits int) float64 {
	pow := math.Pow(10, float64(digits))
	return math.Round(v*pow) / pow
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
