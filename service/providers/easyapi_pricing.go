package providers

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/pkg/billingexpr"
	"easytv-api/service"
	"easytv-api/setting"

	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/parser"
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
//   按量 Token 以账单累计小数，其他单位按成本(人民币) / 0.04 向上取整。v1 先 ×USD汇率 折人民币，v2 已是人民币。
//   使用公开报价的 model_discount 和 group_ratio。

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
	Unit          string   `json:"unit"`                     // 建议计价单位，按量 Token 另有分项费率
	Ratio         float64  `json:"ratio"`                    // 网关原始倍率 / 单价
	Discount      float64  `json:"discount"`                 // 公开模型折扣，1 = 无折扣
	CostUsd       float64  `json:"cost_usd"`                 // 每计价单位成本（美元）
	PriceYuan     float64  `json:"price_yuan"`               // 每计价单位成本（元）
	SuggestPoints int      `json:"suggest_points"`           // 建议积分 = ceil(人民币成本 / 0.04)；未定价 0
	Estimate      string   `json:"estimate"`                 // 折算依据说明
	Resolutions   string   `json:"resolutions"`              // 视频模型支持的分辨率（逗号分隔，从网关分辨率倍率表推出；非视频为空）
	PriceFactors  string   `json:"price_factors"`            // 相对基准档的分辨率 / 参考视频 / 图片分档倍率（JSON）；空串表示不区分
	BillingExpr   string   `json:"billing_expr"`             // 网关原始计费表达式（v1/v2），供管理端展示与审计
	TokenPricing  string   `json:"token_pricing,omitempty"`
	Warning       string   `json:"warning"`  // 表达式无法自动换算时的提示（非空则建议积分为 0，需手填）
	Existing      bool     `json:"existing"` // 是否已在 model_price 表
}

// gatewayPricingModel /pricing 的单条模型（只取需要的字段）。
type gatewayPricingModel struct {
	sourceGroupRatio          float64            // 跨站补价沿用来源站的公开分组倍率
	Model                     string             `json:"model_name"`
	Description               string             `json:"description"`
	Category                  string             `json:"category"`
	QuotaType                 int                `json:"quota_type"`
	ModelDiscount             *float64           `json:"model_discount"` // nil 无折扣，0 明确免费
	ModelRatio                float64            `json:"model_ratio"`
	ModelPrice                float64            `json:"model_price"`
	ImageRatio                *float64           `json:"image_ratio"`
	CacheRatio                *float64           `json:"cache_ratio"`
	CreateCacheRatio          *float64           `json:"create_cache_ratio"`
	AudioRatio                *float64           `json:"audio_ratio"`
	AudioCompletionRatio      *float64           `json:"audio_completion_ratio"`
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
	Success      *bool                 `json:"success"`
	Data         []gatewayPricingModel `json:"data"`
	GroupRatio   map[string]float64    `json:"group_ratio"`
	PricingGroup string                `json:"pricing_group"`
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
	models, err := fetchPricingModels(baseUrl)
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

var errGatewayNotFound = errors.New("网关 404")

// gatewayGetLang 同 gatewayGet，额外带上 Accept-Language（网关据此本地化 description / tags / category）。
func gatewayGetLang(baseUrl, path, apiKey, lang string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(baseUrl, "/")+path, nil)
	if err != nil {
		return nil, err
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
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
	if res.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%w：%s", errGatewayNotFound, gatewayErrorMessage(data))
	}
	if res.StatusCode >= 400 {
		return nil, fmt.Errorf("网关 %d：%s", res.StatusCode, gatewayErrorMessage(data))
	}
	return data, nil
}

const publicImageCatalog = "https://api.easyai.com"

func isOfficialEasyAPICatalog(baseURL string) bool {
	baseURL = strings.TrimRight(baseURL, "/")
	return baseURL == "https://token.easyapi.com" || baseURL == "https://api.easyapi.com"
}

func readGatewayPricing(baseUrl string) (*gatewayPricingResp, error) {
	// 定价接口可能不在调用域名上（setting EasyAPIGatewayPricingBaseUrl），留空才用网关地址
	if v := strings.TrimSpace(setting.GetSettingString(setting.EasyAPIGatewayPricingBaseUrl)); v != "" {
		baseUrl = strings.TrimRight(v, "/")
	}
	// 与模型广场使用同一份匿名报价，不带调用令牌或账户专属分组。
	path := setting.GetGatewayPricingPath()
	body, err := readPublicPrices(baseUrl, path)
	if err != nil {
		return nil, err
	}
	// 只给官方站补价格，不改变自建网关的模型列表，也不切换生成请求的路由。
	if path == "/pricing" && isOfficialEasyAPICatalog(baseUrl) {
		supplementImagePrices(body, publicImageCatalog)
	}
	return body, nil
}

func readPublicPrices(baseUrl, path string) (*gatewayPricingResp, error) {
	data, err := gatewayGet(baseUrl, path, "")
	if err != nil {
		return nil, err
	}
	var body gatewayPricingResp
	if err := json.Unmarshal(data, &body); err != nil {
		return nil, err
	}
	// 旧版报价只返回 data，显式失败或空列表不能用于定价。
	if (body.Success != nil && !*body.Success) || len(body.Data) == 0 {
		return nil, errors.New("网关未返回有效报价")
	}
	return &body, nil
}

// EasyTV 现有手动分档的基准用量估算（中画质 / 1K），单价与折扣均由公开报价提供。
// GPT 的图像输出记在 c，Gemini 单独记在 img_o，不重复计算。
var imageOutputTokens = map[string]float64{
	"gpt-image-2":                 1756,
	"gpt-image-2.5-sunburst":      439,
	"gpt-image-2.5-flare":         439,
	"gemini-3.1-flash-lite-image": 1120,
	"gemini-3.1-flash-image":      1120,
}

func supplementImagePrices(primary *gatewayPricingResp, baseURL string) {
	missing := make(map[string]bool, len(imageOutputTokens))
	for name := range imageOutputTokens {
		missing[name] = true
	}
	for _, m := range primary.Data {
		delete(missing, m.Model)
	}
	if len(missing) == 0 {
		return
	}
	secondary, err := readPublicPrices(baseURL, "/pricing")
	if err != nil {
		common.SysError("EasyAI 图片补价失败，保留原价：" + err.Error())
		return
	}
	for _, m := range secondary.Data {
		if missing[m.Model] && inferGatewayType(m.Category, m.Endpoints, m.Model) == model.TaskTypeImage {
			m.sourceGroupRatio = defaultGroupRatio(*secondary)
			primary.Data = append(primary.Data, m)
		}
	}
}

func fetchPricingModels(baseUrl string) ([]GatewayModel, error) {
	body, err := readGatewayPricing(baseUrl)
	if err != nil {
		return nil, err
	}
	groupRatio := defaultGroupRatio(*body)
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
	if m.sourceGroupRatio > 0 {
		groupRatio = m.sourceGroupRatio
	}
	est := estimateGatewayCost(m, groupRatio)
	raw := m.ModelRatio
	if m.QuotaType == 1 {
		raw = m.ModelPrice
	}
	out := GatewayModel{
		Model:     m.Model,
		Label:     firstNonEmpty(m.Description, m.Model),
		Category:  m.Category,
		Endpoints: m.Endpoints,
		QuotaType: m.QuotaType,
		Type:      est.typ,
		Unit:      est.unit,
		Ratio:     raw,
		Discount:  est.discount,
		Existing:  existing,
	}
	if out.Discount < 0 || out.Discount > 1 {
		out.Warning = "公开折扣超出 0 到 1 的范围"
		return out
	}
	if out.Type == model.TaskTypeText || out.Type == model.TaskTypeAudio {
		if applyTokenQuote(&out, m, groupRatio) {
			return out
		}
	}
	if strings.EqualFold(strings.TrimSpace(m.BillingMode), "tiered_expr") && strings.TrimSpace(m.BillingExpr) != "" {
		points, factors, unit, basis, warn := buildExpressionPricing(m, groupRatio, est.typ)
		out.BillingExpr = m.BillingExpr
		out.Estimate = basis
		if out.Discount < 1 {
			out.Estimate += fmt.Sprintf("，公开折扣 %.3g", out.Discount)
		}
		out.Warning = warn
		out.setPriceFactors(factors)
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
	if est.typ == model.TaskTypeAudio && est.unit == model.PriceUnitSecond {
		out.Unit = model.PriceUnitMillionSeconds
		est.usd *= 1_000_000
		est.basis += "，按百万秒报价"
	}
	yuan := est.usd * setting.GetPricingUsdRate()
	out.CostUsd = roundTo(est.usd, 6)
	out.PriceYuan = roundTo(yuan, 4)
	out.SuggestPoints = SuggestPoints(yuan)
	out.Estimate = est.basis
	out.setPriceFactors(legacyPriceFactors(m, yuan/pointsPriceCNY))
	return out
}

// defaultGroupRatio 公开报价所用分组的倍率（缺省 default，缺失按 1）。
func defaultGroupRatio(body gatewayPricingResp) float64 {
	// EasyAPI 的 usable_group 值为展示名，实际计价分组由 pricing_group 指定。
	name := body.PricingGroup
	if name == "" {
		name = "default"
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

func (m gatewayPricingModel) publicDiscount() float64 {
	if m.ModelDiscount == nil {
		return 1
	}
	return *m.ModelDiscount
}

// estimateGatewayCost 按 quota_type 与任务类型把网关报价折算成「每计价单位的美元成本」。
func estimateGatewayCost(m gatewayPricingModel, groupRatio float64) gatewayCost {
	out := gatewayCost{typ: inferGatewayType(m.Category, m.Endpoints, m.Model), discount: m.publicDiscount()}
	est := setting.GetPricingEstimate()
	ratios, _, _ := pricedVideoTables(m)
	quotaType := m.QuotaType
	if out.typ == model.TaskTypeVideo && quotaType != 1 && len(m.VideoPerSecondRatios) > 0 {
		quotaType = 2
	}
	switch quotaType {
	case 1: // 按次：model_price 美元 / 次
		out.usd = m.ModelPrice
		out.unit = model.PriceUnitCall
		out.basis = fmt.Sprintf("按次 $%.4g/次", m.ModelPrice)
		switch out.typ {
		case model.TaskTypeImage:
			out.unit = model.PriceUnitImage
		case model.TaskTypeVideo:
			if base, key := resolutionBase(ratios); key != "" {
				out.usd *= base
				out.basis += fmt.Sprintf(" × %s 倍率 %.4g", key, base)
			}
		}
	case 2: // 按秒：model_ratio 美元 / 秒 × 分辨率倍率
		out.unit = model.PriceUnitSecond
		out.usd = m.ModelRatio
		if out.typ == model.TaskTypeVideo && m.ModelPrice > 0 {
			out.usd = m.ModelPrice
		}
		out.basis = fmt.Sprintf("按秒 $%.4g/秒", out.usd)
		if len(ratios) == 0 && m.VideoPerSecondRatio > 0 {
			out.usd *= m.VideoPerSecondRatio
			out.basis += fmt.Sprintf(" × 倍率 %.4g", m.VideoPerSecondRatio)
		} else if base, key := resolutionBase(ratios); key != "" {
			out.usd *= base
			out.basis += fmt.Sprintf(" × %s 倍率 %.4g", key, base)
		}
	default: // 按量：仅图片和视频按基准用量折成张价或秒价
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
			if base, key := resolutionBase(ratios); key != "" && base != 1 {
				out.usd *= base
				out.basis += fmt.Sprintf(" × %s 倍率 %.4g", key, base)
			}
		case model.TaskTypeImage:
			out.unit = model.PriceUnitImage
			if tokens := imageOutputTokens[m.Model]; tokens > 0 {
				est.ImageTokens = tokens
			}
			out.usd = perToken * (est.ImageInputTokens + est.ImageTokens*cr)
			out.basis = fmt.Sprintf("按量 输入 $%.4g/百万 token、输出 ×%.4g，按每张 %.0f 输出 token 估算", perMillion, cr, est.ImageTokens)
		case model.TaskTypeAudio, model.TaskTypeText:
			// 按量费率由 applyTokenQuote 逐项换算，不能估成固定次价。
			out.unit = model.PriceUnitMillionTokens
		}
	}
	if out.discount < 1 {
		out.usd *= out.discount
		out.basis += fmt.Sprintf("，公开折扣 %.3g", out.discount)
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
	case cat == "audio", strings.Contains(eps, "transcri"), strings.Contains(eps, "realtime"),
		slices.Contains(model.InferAbilities(name), model.AbilityTranscribe), strings.Contains(eps, "tts"),
		strings.Contains(eps, "speech"), strings.Contains(eps, "audio"):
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
// 档位只从本次实际定价的完整倍率表导出，不拼接已停用的旧表。
// 折扣后按各档精确单价分别取整。先截断倍率或先取整基准价都会多收积分。
// 例如基准 ¥0.075、2K ¥0.12 对应 2 分和 3 分，实际积分倍率为 1.5。
func (m gatewayPricingModel) resolutionPointRatio(basePoints, ratio float64) float64 {
	if base := ceilPoints(basePoints); m.publicDiscount() < 1 && base > 0 {
		return float64(ceilPoints(basePoints*ratio)) / float64(base)
	}
	return roundTo(ratio, 6)
}

func (m *GatewayModel) setPriceFactors(raw string) {
	m.PriceFactors = raw
	if m.Type == model.TaskTypeVideo {
		m.Resolutions = strings.Join(service.PricedResolutions(&model.ModelPrice{PriceFactors: raw}), ",")
	}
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
// v1 系数为美元/1M，先 ×汇率；v2 已是人民币/1M。再 /0.04、乘分组倍率。公开折扣在分档计算后统一应用。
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
	factor := rate / pointsPriceCNY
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
		points, factors, unit, basis, warn = buildImageExpressionPricing(m, groupRatio)
	case model.TaskTypeVideo:
		points, factors, unit, basis, warn = buildVideoExpressionPricing(m, groupRatio)
	case model.TaskTypeAudio:
		points, factors, unit, basis, warn = buildAudioExpressionPricing(m, groupRatio)
	default:
		points, factors, unit, basis, warn = buildTextExpressionPricing(m, groupRatio)
	}
	return points * m.publicDiscount(), factors, unit, basis, warn
}

func buildTextExpressionPricing(m gatewayPricingModel, groupRatio float64) (float64, string, string, string, string) {
	// 仅真正的按次表达式会走到这里。未知按量条件不能按一组样本变成固定价。
	for name := range billingexpr.UsedVars(m.BillingExpr) {
		if name != "tier" && name != "fixed" {
			return 0, "", model.PriceUnitCall, "", "无法核验文本表达式，请手动定价"
		}
	}
	params := billingexpr.TokenParams{}
	p, err := expressionPoints(m.BillingExpr, params, billingexpr.RequestInput{}, groupRatio)
	if err != nil {
		return 0, "", model.PriceUnitCall, "", "表达式无法自动换算：" + err.Error()
	}
	basis := "按次固定报价"
	return p, "", model.PriceUnitCall, basis, ""
}

func buildImageExpressionPricing(m gatewayPricingModel, groupRatio float64) (float64, string, string, string, string) {
	baseReq := billingexpr.RequestInput{Video: &billingexpr.VideoInput{
		ImageCount: 1, OutputImageCount: 1, OutputImageType: "1k", OutputWidth: 1024, OutputHeight: 1024,
	}}
	if tokens := imageOutputTokens[m.Model]; tokens > 0 {
		vars := billingexpr.UsedVars(m.BillingExpr)
		if vars["img_o"] || vars["c"] {
			params := billingexpr.TokenParams{P: setting.GetPricingEstimate().ImageInputTokens, ImageCount: 1}
			if vars["img_o"] {
				params.ImgO = tokens
			} else {
				params.C = tokens
			}
			points, err := expressionPoints(m.BillingExpr, params, baseReq, groupRatio)
			if err != nil || points <= 0 {
				return 0, "", model.PriceUnitImage, "", "图像 token 报价无法自动换算"
			}
			basis := fmt.Sprintf("每张按 %.0f 输入、%.0f 输出 token 估算（中画质 / 1K）", params.P, tokens)
			return points, "", model.PriceUnitImage, basis, ""
		}
	}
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
	eval := func(res string, sec float64, video bool, images int, audio bool) (float64, error) {
		req := billingexpr.RequestInput{Video: &billingexpr.VideoInput{
			Seconds: sec, Resolution: res, HasVideoInput: video, HasImageInput: images > 0, HasAudioOutput: audio,
			ImageCount: images, InputImageCount: images,
			ConfiguredResolutionTiers: resKeys,
		}}
		return expressionPoints(m.BillingExpr, billingexpr.TokenParams{ImageCount: 1}, req, groupRatio)
	}
	base, err := eval(baseKey, 1, false, 0, false)
	if err != nil || base <= 0 {
		return 0, "", model.PriceUnitSecond, "", "视频表达式无法自动换算"
	}
	doc := model.PriceFactorTable{}
	if len(resKeys) > 0 {
		doc.Resolution = map[string]float64{}
		for _, key := range resKeys {
			p, err := eval(key, 1, false, 0, false)
			if err != nil || p <= 0 || math.IsNaN(p) || math.IsInf(p, 0) {
				return 0, "", model.PriceUnitSecond, "", key + " 无法自动换算价格"
			}
			rel := p / base
			if math.Abs(rel-1) < 1e-6 {
				rel = 1
			}
			doc.Resolution[model.NormalizePriceResolution(key)] = m.resolutionPointRatio(base*m.publicDiscount(), rel)
		}
	}
	// 参考视频可以逐档定价。取同一档的 5s/10s 两组价格，分离固定倍率和附加秒数。
	if strings.Contains(m.BillingExpr, "has_video_input") {
		tiers := resKeys
		if len(tiers) == 0 {
			tiers = []string{baseKey}
		}
		input := map[string]float64{}
		var first float64
		same := true
		for i, key := range tiers {
			b5, e1 := eval(key, 5, false, 0, false)
			b10, e2 := eval(key, 10, false, 0, false)
			v5, e3 := eval(key, 5, true, 0, false)
			v10, e4 := eval(key, 10, true, 0, false)
			if e1 != nil || e2 != nil || e3 != nil || e4 != nil || b5 <= 0 || b10 <= 0 || v5 <= 0 || v10 <= 0 {
				return 0, "", model.PriceUnitSecond, "", key + " 参考视频价格无法自动换算"
			}
			scalar, add := splitDurationFactor(v5/b5, v10/b10)
			scalar, add = roundTo(scalar, 6), roundTo(add, 6)
			if scalar <= 0 || add < 0 || i > 0 && math.Abs(add-doc.VideoInputAddSeconds) > 1e-6 {
				return 0, "", model.PriceUnitSecond, "", "参考视频附加时长无法统一换算，请手动配置"
			}
			if i == 0 {
				first, doc.VideoInputAddSeconds = scalar, add
			}
			input[key] = scalar
			same = same && scalar == first
		}
		if !same {
			doc.VideoInput = input
		} else if first != 1 {
			doc.VideoInputRatio = first
		}
	}
	if wanBillsReferenceSeconds(m.Model) && doc.VideoInput == nil && doc.VideoInputRatio == 0 && doc.VideoInputAddSeconds == 0 {
		doc.VideoInputBillSeconds = true
	}
	base5, e5 := eval(baseKey, 5, false, 0, false)
	base10, e10 := eval(baseKey, 10, false, 0, false)
	if e5 == nil && e10 == nil && base5 > 0 && base10 > 0 {
		// 参考图倍率。
		if r5, err := eval(baseKey, 5, false, 1, false); err == nil && r5 > 0 {
			if r10, err := eval(baseKey, 10, false, 1, false); err == nil && r10 > 0 {
				scalar, add := splitDurationFactor(r5/base5, r10/base10)
				// 用两张图和两种时长区分固定按张附加费与按秒倍率。
				extra := r5 - base5
				if extra > 0 && math.Abs(r10-base10-extra) < 1e-6 {
					two, err := eval(baseKey, 5, false, 2, false)
					if err == nil && math.Abs(two-base5-2*extra) < 1e-6 {
						discount := m.publicDiscount()
						if unit := ceilPoints(base * discount); unit > 0 {
							doc.ImageInputRatio = extra * discount / float64(unit)
							scalar, add = 1, 0
						}
					}
				}
				// 有些表达式只在没有参考视频时才进入图片分支。
				if math.Abs(extra) > 1e-6 && strings.Contains(m.BillingExpr, "has_video_input") {
					video, ev := eval(baseKey, 5, true, 0, false)
					mixed, em := eval(baseKey, 5, true, 1, false)
					doc.ReferenceImageWithoutVideo = ev == nil && em == nil && math.Abs(mixed-video) < 1e-6
				}
				if scalar > 0 && math.Abs(scalar-1) >= 1e-6 {
					doc.ReferenceImageRatio = roundTo(scalar, 6)
				}
				if add > 0 {
					doc.ReferenceImageAddSeconds = roundTo(add, 6)
				}
			}
		}
		// 输出音频倍率。
		if a, err := eval(baseKey, 5, false, 0, true); err == nil && a > 0 && math.Abs(a/base5-1) >= 1e-6 {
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

// 只接受线性单价。含输入输出 token、阶梯或固定费用的报价不能用字符数或秒数推算。
func audioLinearVariable(expr string) string {
	_, body := billingexpr.ParseExprVersion(expr)
	tree, err := parser.Parse(body)
	if err != nil {
		return ""
	}
	node := tree.Node
	if call, ok := node.(*ast.CallNode); ok {
		id, ok := call.Callee.(*ast.IdentifierNode)
		if !ok || id.Value != "tier" || len(call.Arguments) != 2 {
			return ""
		}
		node = call.Arguments[1]
	}
	product, ok := node.(*ast.BinaryNode)
	if !ok || product.Operator != "*" {
		return ""
	}
	name, number := product.Left, product.Right
	if _, ok := name.(*ast.IdentifierNode); !ok {
		name, number = number, name
	}
	id, ok := name.(*ast.IdentifierNode)
	if !ok {
		return ""
	}
	switch number.(type) {
	case *ast.IntegerNode, *ast.FloatNode:
		return id.Value
	}
	return ""
}

func buildAudioExpressionPricing(m gatewayPricingModel, groupRatio float64) (float64, string, string, string, string) {
	unit, basis := model.PriceUnitMillionSeconds, "按百万秒报价，整笔按实际秒数取整"
	params := billingexpr.TokenParams{}
	video := &billingexpr.VideoInput{Seconds: 1}
	variable := audioLinearVariable(m.BillingExpr)
	if variable == "" {
		// 与文本相同，允许 tier("base", fixed(...)) 等常量次价。
		if price, _, _, _, warning := buildTextExpressionPricing(m, groupRatio); warning == "" && price > 0 {
			return price, "", model.PriceUnitCall, "按次固定报价", ""
		}
	}
	if variable == "p" && (strings.Contains(strings.ToLower(m.Model), "tts") || slices.Contains(m.Endpoints, "audio-speech")) {
		unit, basis = model.PriceUnitMillionChars, "按百万输入字符报价，分段汇总后整笔取整"
		params.P = 1
	} else if variable != "seconds" {
		return 0, "", model.PriceUnitCall, "", "无法从音频 token 或混合报价确定字符或时长单价，请单独定价"
	}
	points, err := expressionPoints(m.BillingExpr, params, billingexpr.RequestInput{Video: video}, groupRatio)
	if err != nil || points <= 0 {
		return 0, "", unit, "", "音频表达式无法自动换算"
	}
	return points * 1_000_000, "", unit, basis, ""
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

// 只收集无输入时的输出档。参考视频等分支可能有自己的分辨率表。
// 价格统一交给 billingexpr 求值，兼容 resolution_ratio 和直接写单价的条件式。
func expressionResolutionKeys(m gatewayPricingModel) []string {
	_, body := billingexpr.ParseExprVersion(m.BillingExpr)
	tree, err := parser.Parse(body)
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var keys []string
	var visit func(ast.Node)
	visit = func(node ast.Node) {
		switch n := node.(type) {
		case *ast.ConditionalNode:
			if call, ok := n.Cond.(*ast.CallNode); ok {
				if id, ok := call.Callee.(*ast.IdentifierNode); ok {
					switch id.Value {
					case "has_video_input", "has_image_input", "has_audio_input", "has_audio_output":
						visit(n.Exp2)
						return
					}
				}
			}
			visit(n.Cond)
			visit(n.Exp1)
			visit(n.Exp2)
		case *ast.BinaryNode:
			visit(n.Left)
			visit(n.Right)
		case *ast.UnaryNode:
			visit(n.Node)
		case *ast.BuiltinNode:
			for _, arg := range n.Arguments {
				visit(arg)
			}
		case *ast.CallNode:
			if id, ok := n.Callee.(*ast.IdentifierNode); ok && id.Value == "resolution" && len(n.Arguments) == 1 {
				if tier, ok := n.Arguments[0].(*ast.StringNode); ok {
					if k := model.NormalizePriceResolution(tier.Value); k != "" && !seen[k] {
						seen[k] = true
						keys = append(keys, k)
					}
				}
			}
			for _, arg := range n.Arguments {
				visit(arg)
			}
		}
	}
	visit(tree.Node)
	service.SortVideoResolutions(keys)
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
