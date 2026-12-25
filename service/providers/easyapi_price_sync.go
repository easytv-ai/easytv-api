package providers

import (
	"fmt"
	"slices"
	"strings"

	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/service"
	"easytv-api/setting"
)

// RefreshGatewayPrices 只处理已接入模型。先取本地快照，避免慢响应覆盖较新的定价。
func RefreshGatewayPrices() {
	if !setting.IsGatewayEnabled() {
		return
	}
	prices, err := model.GetModelPrices(false)
	if err != nil {
		common.SysError("读取模型定价失败：" + err.Error())
		return
	}
	if len(prices) == 0 {
		return
	}
	// /v1/models 只有模型名，不能用于自动定价。
	body, err := readGatewayPricing(setting.GetGatewayBaseUrl())
	if err != nil {
		common.SysError("自动同步模型价格失败，保留原价：" + err.Error())
		return
	}
	byName := make(map[string]*gatewayPricingModel, len(body.Data))
	for i := range body.Data {
		item := &body.Data[i]
		if _, exists := byName[item.Model]; exists {
			// 同一模型出现多份报价时没有可靠的选择依据。
			byName[item.Model] = nil
			continue
		}
		byName[item.Model] = item
	}
	ratio := defaultGroupRatio(*body)
	for _, price := range prices {
		item := byName[price.Model]
		if item == nil || item.Model == "" || item.QuotaType < 0 || item.QuotaType > 2 {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(item.BillingMode), "tiered_expr") && strings.TrimSpace(item.BillingExpr) == "" {
			continue
		}
		quote := buildGatewayModel(*item, ratio, true)
		fields := gatewayPriceChanges(price, quote)
		if len(fields) == 0 {
			continue
		}
		if err := model.UpdateGatewayPriceFields(price, fields); err != nil {
			common.SysError(fmt.Sprintf("同步模型价格失败 %s：%v", price.Model, err))
			continue
		}
		common.SysLog(fmt.Sprintf("同步模型价格 %s 原标准价=%d 原分档=%s 变更=%v", price.Model, price.PointsPerUnit, price.PriceFactors, fields))
	}
}

func ResolutionsPriced(price *model.ModelPrice, raw string) bool {
	priced := service.PricedResolutions(price)
	if len(priced) == 0 {
		return true
	}
	for _, key := range strings.Split(raw, ",") {
		if strings.TrimSpace(key) != "" && !slices.Contains(priced, model.NormalizePriceResolution(key)) {
			return false
		}
	}
	return true
}

func TokenPriceChanges(price *model.ModelPrice, quote GatewayModel) map[string]any {
	if quote.Unit != model.PriceUnitMillionTokens {
		return nil
	}
	return gatewayPriceChanges(price, quote)
}
func gatewayPriceChanges(price *model.ModelPrice, quote GatewayModel) map[string]any {
	// 计价口径发生变化时交给管理员确认，避免把每次价格直接当成每秒价格。
	if quote.Warning != "" || quote.SuggestPoints <= 0 || quote.Type != price.Type {
		return nil
	}
	if quote.Unit == model.PriceUnitMillionTokens {
		if price.AutoPrice == nil || !*price.AutoPrice || price.PointsPerUnit <= 0 || quote.TokenPricing == "" || model.HasManualFactors(price.PriceFactors) {
			return nil
		}
		if price.Unit != quote.Unit && ((price.Unit != model.PriceUnitCall && !(price.Type == model.TaskTypeAudio && price.Unit == model.PriceUnitSecond)) || price.MemberPointsPerUnit != 0 || price.PromoPointsPerUnit != 0) {
			return nil
		}
		if price.TokenPricing == quote.TokenPricing && price.Unit == quote.Unit && price.PointsPerUnit == quote.SuggestPoints {
			return nil
		}
		return map[string]any{"unit": quote.Unit, "points_per_unit": quote.SuggestPoints, "token_pricing": quote.TokenPricing}
	}
	if quote.Unit != price.Unit {
		// 仅迁移明确跟价的旧音频秒价，避免把手工会员价或促销价误当成百万单位价。
		if price.Type == model.TaskTypeAudio && price.Unit == model.PriceUnitSecond &&
			(quote.Unit == model.PriceUnitMillionChars || quote.Unit == model.PriceUnitMillionSeconds) &&
			price.AutoPrice != nil && *price.AutoPrice && price.PointsPerUnit > 0 && price.MemberPointsPerUnit == 0 && price.PromoPointsPerUnit == 0 && !model.HasManualFactors(price.PriceFactors) {
			return map[string]any{"unit": quote.Unit, "points_per_unit": quote.SuggestPoints}
		}
		return nil
	}
	fields := map[string]any{}
	next, changed := refreshedPriceFactors(price.PriceFactors, quote.PriceFactors)
	if changed && !model.ValidPriceFactors(next) {
		return nil
	}
	if price.Type == model.TaskTypeVideo && !ResolutionsPriced(&model.ModelPrice{PriceFactors: next}, price.Resolutions) {
		common.SysError(fmt.Sprintf("模型 %s 新倍率缺少已上架分辨率，保留原价及倍率", price.Model))
		return nil
	}
	if changed {
		fields["price_factors"] = next
	}
	if price.AutoPrice == nil {
		// 旧数据没有标记来源。首次有效比对只确定跟随方式，保留不同的手填价和免费价。
		fields["auto_price"] = price.PointsPerUnit == quote.SuggestPoints
	} else if *price.AutoPrice && price.PointsPerUnit != quote.SuggestPoints {
		fields["points_per_unit"] = quote.SuggestPoints
	}
	return fields
}
