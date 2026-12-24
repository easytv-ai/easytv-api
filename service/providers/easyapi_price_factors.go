package providers

import (
	"encoding/json"
	"math"
	"strings"

	"easytv-api/model"
)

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
	if len(m.VideoPerSecondRatios) > 0 {
		return m.VideoPerSecondRatios, m.VideoInputPerSecondRatios, m.VideoInputPerSecondRatio
	}
	if m.QuotaType == 2 {
		if m.VideoPerSecondRatio > 0 {
			return nil, m.VideoInputPerSecondRatios, m.VideoInputPerSecondRatio
		}
		return m.VideoRatios, m.VideoInputPerSecondRatios, m.VideoInputPerSecondRatio
	}
	return m.VideoRatios, m.VideoInputRatios, m.VideoInputRatio
}

// legacyPriceFactors 旧版按次、按秒和按量报价使用与建议积分相同的基准档。
func legacyPriceFactors(m gatewayPricingModel, basePoints float64) string {
	res, input, scalar := pricedVideoTables(m)
	billSeconds := wanBillsReferenceSeconds(m.Model) && len(input) == 0 && scalar <= 0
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
			doc.Resolution[norm] = m.resolutionPointRatio(basePoints, rel)
		}
	}
	if len(input) > 0 {
		doc.VideoInput = map[string]float64{}
		for key, value := range input {
			norm := model.NormalizePriceResolution(key)
			if norm == "" || value <= 0 || (math.Abs(value-1) < 1e-6 && (scalar <= 0 || scalar == 1)) {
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
	if billSeconds && doc.VideoInput == nil && doc.VideoInputRatio == 0 {
		doc.VideoInputBillSeconds = true
	}
	if len(doc.Resolution) == 0 && doc.VideoInput == nil && doc.VideoInputRatio == 0 && !doc.VideoInputBillSeconds {
		return ""
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return ""
	}
	return string(raw)
}

// refreshedPriceFactors 定时刷新时某个模型的倍率表该不该换。
// 网关这次没给倍率（/pricing 失败退到 /v1/models、或该模型表达式没算出来）时保留原值：
// 写成空串等于把高分辨率、参考视频、带音频全部降回基准价。
func refreshedPriceFactors(stored, fromGateway string) (next string, changed bool) {
	fromGateway = strings.TrimSpace(fromGateway)
	if fromGateway == "" || fromGateway == stored || model.HasManualFactors(stored) {
		return stored, false
	}
	return fromGateway, true
}
