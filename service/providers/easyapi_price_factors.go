package providers

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"

	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/setting"
)

// gatewayPriceFactors 把网关的分辨率倍率、参考视频倍率收成相对基准档的 JSON。
// 基准档与 estimateGatewayCost 相同：优先 720P，否则最低档。基准档倍率记成 1，
// 这样已经导入的 points_per_unit 仍然是用户现在看到的那一档，换分辨率才加减。
// 参考视频倍率没有折进单价，原样留下，扣费时有 reference_video 再乘。
func gatewayPriceFactors(m gatewayPricingModel) string {
	res, input, scalar := pricedVideoTables(m)
	addSeconds := 0.0
	if len(res) == 0 && strings.EqualFold(strings.TrimSpace(m.BillingMode), "tiered_expr") {
		if er, ei, es, add := parseBillingVideoFactors(m.BillingExpr); len(er) > 0 || len(ei) > 0 || es > 0 || add > 0 {
			res, input, scalar, addSeconds = er, ei, es, add
		}
	}
	// 万相 3.0 的表达式只按输出秒数计价，官方却是「参考视频秒数 + 输出秒数」。表达式里没有参考视频因子时补上这条。
	billSeconds := wanBillsReferenceSeconds(m.Model) && len(input) == 0 && scalar <= 0 && addSeconds <= 0
	return encodeRelativeFactors(res, input, scalar, addSeconds, billSeconds)
}

func wanBillsReferenceSeconds(modelName string) bool {
	switch strings.ToLower(strings.TrimSpace(modelName)) {
	case "wan3.0-video", "wan3.0-video-prime":
		return true
	default:
		return false
	}
}

// pricedVideoTables 选出和建议积分同一张倍率表，避免扣费再乘一次已经折进单价的档。
func pricedVideoTables(m gatewayPricingModel) (map[string]float64, map[string]float64, float64) {
	switch m.QuotaType {
	case 1:
		if len(m.VideoPerSecondRatios) > 0 {
			return m.VideoPerSecondRatios, m.VideoInputPerSecondRatios, m.VideoInputPerSecondRatio
		}
		if len(m.VideoRatios) > 0 {
			return m.VideoRatios, m.VideoInputRatios, m.VideoInputRatio
		}
	case 2:
		if m.VideoPerSecondRatio > 0 {
			return nil, m.VideoInputPerSecondRatios, m.VideoInputPerSecondRatio
		}
		return m.VideoPerSecondRatios, m.VideoInputPerSecondRatios, m.VideoInputPerSecondRatio
	default:
		if len(m.VideoRatios) > 0 {
			return m.VideoRatios, m.VideoInputRatios, m.VideoInputRatio
		}
		if len(m.VideoPerSecondRatios) > 0 {
			return m.VideoPerSecondRatios, m.VideoInputPerSecondRatios, m.VideoInputPerSecondRatio
		}
	}
	return nil, nil, 0
}

func encodeRelativeFactors(res, input map[string]float64, scalar, addSeconds float64, billSeconds bool) string {
	doc := model.PriceFactorTable{}
	base, _ := resolutionBase(res)
	if base <= 0 {
		base = 1
	}
	if len(res) > 0 {
		doc.Resolution = map[string]float64{}
		for key, value := range res {
			norm := model.NormalizePriceResolution(key)
			if norm == "" || value <= 0 {
				continue
			}
			if _, exists := doc.Resolution[norm]; exists {
				continue
			}
			rel := value / base
			if math.Abs(rel-1) < 1e-6 {
				rel = 1
			}
			doc.Resolution[norm] = roundTo(rel, 6)
		}
		if !ratioMapMatters(doc.Resolution) {
			doc.Resolution = nil
		}
	}
	if len(input) > 0 {
		doc.VideoInput = map[string]float64{}
		for key, value := range input {
			norm := model.NormalizePriceResolution(key)
			if norm == "" || value <= 0 || math.Abs(value-1) < 1e-6 {
				continue
			}
			if _, exists := doc.VideoInput[norm]; exists {
				continue
			}
			doc.VideoInput[norm] = roundTo(value, 6)
		}
		if len(doc.VideoInput) == 0 {
			doc.VideoInput = nil
		}
	}
	if scalar > 0 && math.Abs(scalar-1) >= 1e-6 {
		doc.VideoInputRatio = roundTo(scalar, 6)
	}
	if addSeconds > 0 {
		doc.VideoInputAddSeconds = roundTo(addSeconds, 6)
	}
	if billSeconds && doc.VideoInput == nil && doc.VideoInputRatio == 0 && doc.VideoInputAddSeconds == 0 {
		doc.VideoInputBillSeconds = true
	}
	if doc.Resolution == nil && doc.VideoInput == nil && doc.VideoInputRatio == 0 && doc.VideoInputAddSeconds == 0 && !doc.VideoInputBillSeconds {
		return ""
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return ""
	}
	return string(raw)
}

func ratioMapMatters(mp map[string]float64) bool {
	for _, value := range mp {
		if math.Abs(value-1) >= 1e-6 {
			return true
		}
	}
	return false
}

var (
	resolutionPairPattern     = regexp.MustCompile(`resolution\("([^"]+)"\)\s*\?\s*resolution_ratio\("([^"]+)",\s*([0-9.eE+-]+)\)`)
	contentFactorPattern      = regexp.MustCompile(`has_(?:video_input|image_input|audio_input|audio_output)\(\)`)
	videoInputScalarPattern   = regexp.MustCompile(`has_video_input\(\)\s*\?\s*([0-9.]+)\s*:\s*1`)
	videoInputDurationPattern = regexp.MustCompile(`has_video_input\(\)\s*\?\s*\(1\s*\+\s*([0-9.]+)\s*/\s*(?:max\(\s*)?seconds`)
)

// parseBillingVideoFactors 从计费表达式里拆分辨率倍率和含视频输入倍率。
// 表达式没写分辨率时返回空。含视频输入因子里的分辨率链归到 input，不和单价档混在一起。
func parseBillingVideoFactors(expr string) (map[string]float64, map[string]float64, float64, float64) {
	expr = strings.TrimSpace(expr)
	if expr == "" || !strings.Contains(expr, "resolution(") {
		return nil, nil, 0, 0
	}
	spans := contentFactorSpans(expr)
	resRaw := map[string]float64{}
	inputRaw := map[string]float64{}
	for _, match := range resolutionPairPattern.FindAllStringSubmatchIndex(expr, -1) {
		if len(match) < 8 {
			continue
		}
		tier := expr[match[2]:match[3]]
		value, err := strconv.ParseFloat(expr[match[6]:match[7]], 64)
		if err != nil || value <= 0 || tier == "" {
			continue
		}
		if spanContains(spans, match[0]) {
			inputRaw[tier] = value
			continue
		}
		resRaw[tier] = value
	}
	var scalar, addSeconds float64
	content := contentSpanText(expr, spans)
	if found := videoInputScalarPattern.FindStringSubmatch(content); len(found) == 2 {
		if value, err := strconv.ParseFloat(found[1], 64); err == nil && value > 0 && math.Abs(value-1) >= 1e-6 {
			scalar = value
		}
	}
	if found := videoInputDurationPattern.FindStringSubmatch(expr); len(found) == 2 {
		if value, err := strconv.ParseFloat(found[1], 64); err == nil && value > 0 {
			addSeconds = value
		}
	}
	return collapseResolutionPairs(resRaw), collapseResolutionPairs(inputRaw), scalar, addSeconds
}

func collapseResolutionPairs(raw map[string]float64) map[string]float64 {
	if len(raw) == 0 {
		return nil
	}
	out := map[string]float64{}
	for tier, value := range raw {
		lower := strings.ToLower(tier)
		if !strings.HasSuffix(lower, "p") {
			if other, ok := raw[tier+"p"]; ok && other == value {
				continue
			}
		}
		key := model.NormalizePriceResolution(tier)
		if key == "" {
			continue
		}
		if _, exists := out[key]; exists {
			continue
		}
		out[key] = value
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func contentFactorSpans(expr string) [][2]int {
	locs := contentFactorPattern.FindAllStringIndex(expr, -1)
	spans := make([][2]int, 0, len(locs))
	for _, loc := range locs {
		if spanContains(spans, loc[0]) {
			continue
		}
		spans = append(spans, factorSpanContaining(expr, loc[0]))
	}
	return spans
}

func spanContains(spans [][2]int, at int) bool {
	for _, span := range spans {
		if at >= span[0] && at < span[1] {
			return true
		}
	}
	return false
}

func contentSpanText(expr string, spans [][2]int) string {
	if len(spans) == 0 {
		return ""
	}
	var b strings.Builder
	for _, span := range spans {
		if span[0] < 0 || span[1] > len(expr) || span[0] >= span[1] {
			continue
		}
		b.WriteString(expr[span[0]:span[1]])
		b.WriteByte('\n')
	}
	return b.String()
}

// factorSpanContaining 取包含 pos 的顶层乘法因子区间（tier(...) 体内，基线深度 1）。
func factorSpanContaining(expr string, pos int) [2]int {
	depth := 0
	start := 0
	end := len(expr)
	for i := 0; i < len(expr); i++ {
		switch expr[i] {
		case '(':
			depth++
		case ')':
			if depth == 1 {
				end = i
				return [2]int{start, end}
			}
			if depth > 0 {
				depth--
			}
		case '*', '+':
			if depth != 1 {
				continue
			}
			if i < pos {
				start = i + 1
			} else {
				end = i
				return [2]int{start, end}
			}
		}
	}
	return [2]int{start, end}
}

// refreshedPriceFactors 启动刷新时某个模型的倍率表该不该换。
// 网关这次没给倍率（/pricing 失败退到 /v1/models、或该模型表达式没算出来）时保留原值：
// 写成空串等于把高分辨率、参考视频、带音频全部降回基准价。
func refreshedPriceFactors(stored, fromGateway string) (next string, changed bool) {
	fromGateway = strings.TrimSpace(fromGateway)
	if fromGateway == "" || fromGateway == stored || model.HasManualFactors(stored) {
		return stored, false
	}
	return fromGateway, true
}

// RefreshStoredPriceFactors 用网关当前报价刷新已有模型的倍率表，不改运营填过的单价。
// 启动时跑一次：否则老的定价行没有这张表，换分辨率仍然同价。
func RefreshStoredPriceFactors() {
	if !setting.IsGatewayEnabled() {
		return
	}
	list, err := FetchGatewayModels(setting.GetGatewayBaseUrl(), setting.GetGatewayKey())
	if err != nil {
		common.SysLog("refresh price factors skipped: " + err.Error())
		return
	}
	prices, err := model.GetModelPrices(false)
	if err != nil {
		common.SysLog("refresh price factors skipped: " + err.Error())
		return
	}
	byName := map[string]GatewayModel{}
	for _, item := range list {
		byName[item.Model] = item
	}
	updated := 0
	for _, price := range prices {
		item, ok := byName[price.Model]
		if !ok {
			continue
		}
		next, changed := refreshedPriceFactors(price.PriceFactors, item.PriceFactors)
		if !changed {
			continue
		}
		if err := model.UpdateGatewayPriceFields(price, map[string]any{"price_factors": next}); err != nil {
			common.SysError("refresh price factors " + price.Model + ": " + err.Error())
			continue
		}
		// 倍率直接影响扣分，每次变更都留痕，方便事后对账
		common.SysLog("price factors changed: " + price.Model + " " + price.PriceFactors + " -> " + next)
		updated++
	}
	if updated > 0 {
		common.SysLog("price factors refreshed: " + strconv.Itoa(updated))
	}
}
