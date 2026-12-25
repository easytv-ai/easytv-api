package controller

import (
	"fmt"
	"strconv"
	"strings"

	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/service"
	"easytv-api/service/providers"
	"easytv-api/setting"

	"github.com/gin-gonic/gin"
)

// gatewayConfigView 网关/存储配置视图（敏感值只回传是否有值）。
func gatewayConfigView() gin.H {
	return gin.H{
		"gateway": gin.H{
			"base_url":    setting.GetGatewayBaseUrl(),
			"has_api_key": setting.GetGatewayKey() != "",
			"enabled":     setting.IsGatewayEnabled(),
			// 账户余额巡检（API.md 38）：控制台系统访问令牌只回是否有值
			"has_access_token": setting.GetGatewayAccessToken() != "",
			"user_id":          setting.GetGatewayUserId(),
		},
		"pricing": gin.H{
			"markup_rate": setting.GetPricingMarkupRate(),
			"points_rate": setting.GetPricingPointsRate(),
			"usd_rate":    setting.GetPricingUsdRate(),
			"path":        setting.GetGatewayPricingPath(),
			"base_url":    setting.GetGatewayPricingBaseUrl(),
		},
		"upload_base_url": setting.GetUploadBaseUrl(),
		"cover":           service.CoverCapabilities(),
		"qiniu": gin.H{
			"has_keys":     setting.IsQiniuEnabled(),
			"bucket":       setting.GetQiniuBucketName(),
			"project_code": setting.GetQiniuProjectCode(),
			"domain":       setting.GetQiniuDomain(),
		},
	}
}

// AdminGetGatewayConfig 网关/存储配置（GET /admin/gateway/config，敏感值脱敏）。
func AdminGetGatewayConfig(c *gin.Context) {
	common.ApiSuccess(c, gatewayConfigView())
}

// AdminUpdateGatewayConfig 更新网关/存储配置（PUT /admin/gateway/config）。
// 写入 setting 后立即重建 provider 与存储，无需等 60s 周期。
func AdminUpdateGatewayConfig(c *gin.Context) {
	var payload struct {
		BaseUrl *string `json:"base_url"`
		ApiKey  *string `json:"api_key"`
		Enabled *bool   `json:"enabled"`
		// 账户余额巡检用的控制台访问令牌与用户 ID（API.md 38）
		AccessToken *string `json:"access_token"`
		UserId      *string `json:"user_id"`

		MarkupRate     *float64 `json:"markup_rate"`
		PointsRate     *float64 `json:"points_rate"`
		UsdRate        *float64 `json:"usd_rate"`
		PricingPath    *string  `json:"pricing_path"`
		PricingBaseUrl *string  `json:"pricing_base_url"`

		UploadBaseUrl *string `json:"upload_base_url"`

		QiniuAccessKey   *string `json:"qiniu_access_key"`
		QiniuSecretKey   *string `json:"qiniu_secret_key"`
		QiniuBucket      *string `json:"qiniu_bucket"`
		QiniuProjectCode *string `json:"qiniu_project_code"`
		QiniuDomain      *string `json:"qiniu_domain"`
	}
	if err := common.DecodeJson(c.Request.Body, &payload); err != nil {
		common.ApiErrorMsg(c, "无效的参数")
		return
	}
	if payload.BaseUrl != nil {
		v := strings.TrimRight(strings.TrimSpace(*payload.BaseUrl), "/")
		if v == "" {
			common.ApiErrorMsg(c, "网关地址不能为空")
			return
		}
		if err := model.UpdateSetting(setting.EasyAPIGatewayBaseUrl, v); err != nil {
			common.ApiErrorMsg(c, "保存失败")
			return
		}
	}
	if payload.ApiKey != nil {
		// 允许置空关闭网关；非空时去掉首尾空白与可能的 Bearer 前缀
		key := strings.TrimSpace(*payload.ApiKey)
		key = strings.TrimPrefix(key, "Bearer ")
		if err := model.UpdateSetting(setting.EasyAPIGatewayKey, key); err != nil {
			common.ApiErrorMsg(c, "保存失败")
			return
		}
	}
	if payload.AccessToken != nil {
		tok := strings.TrimPrefix(strings.TrimSpace(*payload.AccessToken), "Bearer ")
		if err := model.UpdateSetting(setting.EasyAPIGatewayAccessToken, tok); err != nil {
			common.ApiErrorMsg(c, "保存失败")
			return
		}
		service.InvalidateGatewayBalanceCache()
	}
	if payload.UserId != nil {
		if err := model.UpdateSetting(setting.EasyAPIGatewayUserId, strings.TrimSpace(*payload.UserId)); err != nil {
			common.ApiErrorMsg(c, "保存失败")
			return
		}
		service.InvalidateGatewayBalanceCache()
	}
	if payload.Enabled != nil {
		val := "false"
		if *payload.Enabled {
			val = "true"
		}
		if err := model.UpdateSetting(setting.EasyAPIGatewayEnabled, val); err != nil {
			common.ApiErrorMsg(c, "保存失败")
			return
		}
	}
	if payload.MarkupRate != nil {
		if *payload.MarkupRate <= 0 {
			common.ApiErrorMsg(c, "毛利系数必须为正")
			return
		}
		if err := model.UpdateSetting(setting.EasyAIPricingMarkupRate, strconv.FormatFloat(*payload.MarkupRate, 'f', -1, 64)); err != nil {
			common.ApiErrorMsg(c, "保存失败")
			return
		}
	}
	if payload.PointsRate != nil {
		if *payload.PointsRate <= 0 {
			common.ApiErrorMsg(c, "积分/元汇率必须为正")
			return
		}
		if err := model.UpdateSetting(setting.EasyAIPricingPointsRate, strconv.FormatFloat(*payload.PointsRate, 'f', -1, 64)); err != nil {
			common.ApiErrorMsg(c, "保存失败")
			return
		}
	}
	if payload.UsdRate != nil {
		if *payload.UsdRate <= 0 {
			common.ApiErrorMsg(c, "汇率必须为正")
			return
		}
		if err := model.UpdateSetting(setting.EasyAIPricingUsdRate, strconv.FormatFloat(*payload.UsdRate, 'f', -1, 64)); err != nil {
			common.ApiErrorMsg(c, "保存失败")
			return
		}
	}
	if payload.PricingPath != nil {
		// 空值恢复默认（/pricing）；非空时归一化为 "/xxx"
		norm := strings.Trim(strings.TrimSpace(*payload.PricingPath), "/")
		if err := model.UpdateSetting(setting.EasyAPIGatewayPricingPath, norm); err != nil {
			common.ApiErrorMsg(c, "保存失败")
			return
		}
	}
	if payload.PricingBaseUrl != nil {
		// 空值 = 与网关同域名；非空要求带协议，避免拼出无效地址
		v := strings.TrimRight(strings.TrimSpace(*payload.PricingBaseUrl), "/")
		if v != "" && !strings.HasPrefix(v, "http://") && !strings.HasPrefix(v, "https://") {
			common.ApiErrorMsg(c, "定价地址必须以 http:// 或 https:// 开头")
			return
		}
		if err := model.UpdateSetting(setting.EasyAPIGatewayPricingBaseUrl, v); err != nil {
			common.ApiErrorMsg(c, "保存失败")
			return
		}
	}
	if payload.UploadBaseUrl != nil {
		v := strings.TrimRight(strings.TrimSpace(*payload.UploadBaseUrl), "/")
		if err := model.UpdateSetting(setting.UploadBaseUrl, v); err != nil {
			common.ApiErrorMsg(c, "保存失败")
			return
		}
	}
	if payload.QiniuAccessKey != nil {
		if err := model.UpdateSetting(setting.QiniuAccessKey, strings.TrimSpace(*payload.QiniuAccessKey)); err != nil {
			common.ApiErrorMsg(c, "保存失败")
			return
		}
	}
	if payload.QiniuSecretKey != nil {
		if err := model.UpdateSetting(setting.QiniuSecretKey, strings.TrimSpace(*payload.QiniuSecretKey)); err != nil {
			common.ApiErrorMsg(c, "保存失败")
			return
		}
	}
	if payload.QiniuBucket != nil {
		if err := model.UpdateSetting(setting.QiniuBucketName, strings.TrimSpace(*payload.QiniuBucket)); err != nil {
			common.ApiErrorMsg(c, "保存失败")
			return
		}
	}
	if payload.QiniuProjectCode != nil {
		if err := model.UpdateSetting(setting.QiniuProjectCode, strings.TrimSpace(*payload.QiniuProjectCode)); err != nil {
			common.ApiErrorMsg(c, "保存失败")
			return
		}
	}
	if payload.QiniuDomain != nil {
		if err := model.UpdateSetting(setting.QiniuDomain, strings.TrimRight(strings.TrimSpace(*payload.QiniuDomain), "/")); err != nil {
			common.ApiErrorMsg(c, "保存失败")
			return
		}
	}

	// 立即生效：重建 provider 与存储（失败不阻塞，60s 周期任务兜底重试）
	providers.RefreshProviderFromSettings()
	service.ApplyStorageConfig()
	common.ApiSuccess(c, gatewayConfigView())
}

// AdminFetchGatewayModels 从网关拉取模型列表与定价（GET /admin/gateway/fetch-models）。
func AdminFetchGatewayModels(c *gin.Context) {
	models, err := providers.FetchGatewayModels(setting.GetGatewayBaseUrl(), setting.GetGatewayKey())
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, gin.H{
		"base_url": setting.GetGatewayBaseUrl(),
		"models":   models,
	})
}

// gatewayModelImportItem 导入用模型条目（model 必填；其余缺省取合理默认）。
type gatewayModelImportItem struct {
	Model               string `json:"model"`
	Type                string `json:"type"`
	Unit                string `json:"unit"`
	PointsPerUnit       int    `json:"points_per_unit"`
	MemberPointsPerUnit int    `json:"member_points_per_unit"`
	// Resolutions 视频模型支持的分辨率（逗号分隔），fetch-models 从网关分辨率倍率表推出；已存在的模型只在原值为空时补上
	Resolutions string `json:"resolutions"`
	// PriceFactors 相对基准档的分辨率 / 参考视频倍率（JSON）。保留手动设置的分档，除非显式重算。
	PriceFactors string `json:"price_factors"`
}

// AdminImportGatewayModels 把网关模型导入 model_price（POST /admin/gateway/models/import）。
// 已存在的模型只补 type/unit 与空展示名（不动价格、状态和已有展示名）；新模型必须带正积分，缺省或 0 的跳过并在 skipped_models 里返回，由运营手动定价。
// 展示名（model_price.label）是运营自定义的名称，网关只有一段 description，不能拿来当名字；
// 导入时按模型标识生成可读名（qwen-image-2.0-pro → Qwen Image 2.0 Pro），只填空值，不覆盖手改名。
// 新模型默认按 GrowthNewModelPromo* 写入首发价，请求 auto_promo=false 可关闭本次导入的自动首发价。
func AdminImportGatewayModels(c *gin.Context) {
	var req struct {
		Models    []gatewayModelImportItem `json:"models"`
		AutoPromo *bool                    `json:"auto_promo"`
		// Reprice 显式按网关新规则重算已有模型价格（默认 false 保留运营手填价）。
		Reprice *bool `json:"reprice"`
	}
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiErrorMsg(c, "无效的参数")
		return
	}
	if len(req.Models) == 0 {
		common.ApiErrorMsg(c, "请至少提供一个模型")
		return
	}
	existingPrices, err := model.GetModelPrices(false)
	if err != nil {
		respondModelError(c, err, "查询定价失败")
		return
	}
	existing := map[string]*model.ModelPrice{}
	for _, p := range existingPrices {
		existing[p.Model] = p
	}

	autoPromo := req.AutoPromo == nil || *req.AutoPromo
	reprice := req.Reprice != nil && *req.Reprice
	var quotes map[string]providers.GatewayModel
	for _, m := range req.Models {
		if strings.TrimSpace(m.Unit) == model.PriceUnitMillionTokens {
			quotes, err = providers.GatewayTokenQuotes()
			if err != nil {
				common.ApiErrorMsg(c, "无法核验网关 Token 报价")
				return
			}
			break
		}
	}
	created, updated, skipped, promoted := 0, 0, 0, 0
	skippedModels := make([]string, 0)
	promotedModels := make([]string, 0)
	for _, m := range req.Models {
		name := strings.TrimSpace(m.Model)
		if name == "" {
			continue
		}
		factors := strings.TrimSpace(m.PriceFactors)
		if factors != "" && !model.ValidPriceFactors(factors) {
			skipped++
			skippedModels = append(skippedModels, name)
			continue
		}
		taskType := strings.TrimSpace(m.Type)
		if !model.IsValidTaskType(taskType) {
			taskType = model.TaskTypeText
		}
		unit := strings.TrimSpace(m.Unit)
		tokenPricing := ""
		switch unit {
		case model.PriceUnitMillionTokens:
			quote := quotes[name]
			if quote.Type != taskType || quote.Unit != unit || quote.TokenPricing == "" || quote.SuggestPoints <= 0 || quote.SuggestPoints != m.PointsPerUnit {
				skipped++
				skippedModels = append(skippedModels, name)
				continue
			}
			tokenPricing = quote.TokenPricing
			factors = ""
		case model.PriceUnitSecond, model.PriceUnitImage, model.PriceUnitCall, model.PriceUnitMillionChars, model.PriceUnitMillionSeconds:
		default:
			skipped++
			skippedModels = append(skippedModels, name)
			continue
		}
		if taskType != model.TaskTypeAudio && (unit == model.PriceUnitMillionChars || unit == model.PriceUnitMillionSeconds) {
			skipped++
			skippedModels = append(skippedModels, name)
			continue
		}
		if old, ok := existing[name]; ok {
			// 已存在：补 type/unit 和空展示名，不改价格与状态
			fields := map[string]any{}
			if old.AutoPrice != nil && !*old.AutoPrice || old.Unit == model.PriceUnitMillionTokens && unit != old.Unit {
				skipped++
				skippedModels = append(skippedModels, name)
				continue
			}
			if tokenPricing != "" {
				delta := providers.TokenPriceChanges(old, quotes[name])
				if !reprice || len(delta) == 0 {
					skipped++
					skippedModels = append(skippedModels, name)
					continue
				}
				fields = delta
			}
			if old.Type != taskType {
				fields["type"] = taskType
			}
			if taskType == model.TaskTypeAudio && old.Unit != unit {
				// 不允许仅换单位，保留原数值会把秒价误用为百万单位价。
				if !reprice || m.PointsPerUnit <= 0 || old.MemberPointsPerUnit != 0 || old.PromoPointsPerUnit != 0 {
					skipped++
					skippedModels = append(skippedModels, name)
					continue
				}
			}
			if old.Unit != unit {
				fields["unit"] = unit
			}
			// 展示名只补空：运营手填过或已自动生成过就不覆盖
			if strings.TrimSpace(old.Label) == "" {
				if pretty := model.PrettyModelName(name); pretty != "" {
					fields["label"] = pretty
				}
			}
			// 分辨率只补空：运营手工填过就不覆盖
			if res := model.NormalizeResolutions(m.Resolutions); res != "" && strings.TrimSpace(old.Resolutions) == "" {
				fields["resolutions"] = res
			}
			if factors != "" && factors != old.PriceFactors && !model.HasManualFactors(old.PriceFactors) {
				fields["price_factors"] = factors
			}
			// 显式重算：覆盖单价/单位/分档（运营确认后才走这里），不动会员价/促销/状态。
			if reprice && m.PointsPerUnit > 0 {
				fields["points_per_unit"] = m.PointsPerUnit
				fields["unit"] = unit
				if res := model.NormalizeResolutions(m.Resolutions); res != "" {
					fields["resolutions"] = res
				}
				if factors != "" {
					fields["price_factors"] = factors
				}
			}
			// 校验最终写入的组合，包含本次导入保留的旧档位和旧倍率。
			if taskType == model.TaskTypeVideo {
				res, table := old.Resolutions, old.PriceFactors
				if value, ok := fields["resolutions"].(string); ok {
					res = value
				}
				if value, ok := fields["price_factors"].(string); ok {
					table = value
				}
				if !providers.ResolutionsPriced(&model.ModelPrice{PriceFactors: table}, res) {
					skipped++
					skippedModels = append(skippedModels, name)
					continue
				}
			}
			if len(fields) > 0 {
				if err := model.UpdateGatewayPriceFields(old, fields); err != nil {
					common.SysError(fmt.Sprintf("update model price failed: %s: %v", name, err))
					skipped++
					skippedModels = append(skippedModels, name)
					continue
				}
			}
			updated++
			continue
		}
		points := m.PointsPerUnit
		if points <= 0 {
			// 网关没给建议积分的模型不能默认 1 分入库，跳过交给运营手动定价
			skipped++
			skippedModels = append(skippedModels, name)
			continue
		}
		member := m.MemberPointsPerUnit
		if member < 0 {
			member = 0
		}
		p := &model.ModelPrice{
			Model:               name,
			Type:                taskType,
			Label:               model.PrettyModelName(name),
			Unit:                unit,
			TokenPricing:        tokenPricing,
			PointsPerUnit:       points,
			AutoPrice:           new(true),
			AutoParams:          true,
			MemberPointsPerUnit: member,
			Resolutions:         model.NormalizeResolutions(m.Resolutions),
			PriceFactors:        factors,
		}
		if p.Type == model.TaskTypeVideo && !providers.ResolutionsPriced(p, p.Resolutions) {
			skipped++
			skippedModels = append(skippedModels, name)
			continue
		}
		withPromo := tokenPricing == "" && autoPromo && service.ApplyNewModelPromo(p)
		if err := p.Insert(); err != nil {
			common.SysError(fmt.Sprintf("import model price failed: %s: %v", name, err))
			skipped++
			skippedModels = append(skippedModels, name)
			continue
		}
		created++
		if withPromo {
			promoted++
			promotedModels = append(promotedModels, name)
		}
	}
	common.ApiSuccess(c, gin.H{
		"created": created, "updated": updated, "skipped": skipped, "skipped_models": skippedModels,
		"promoted": promoted, "promoted_models": promotedModels,
	})
}

// AdminGatewayBalance GET /admin/gateway/balance?refresh=1：网关令牌剩余额度与近 30 天用量（API.md 38）。
// 网关没接或不支持账单接口时 success=false，前端显示「—」即可。
func AdminGatewayBalance(c *gin.Context) {
	b, err := service.CachedGatewayBalance(c.Query("refresh") == "1")
	if err != nil {
		common.ApiError(c, err)
		return
	}
	threshold := setting.GetGatewayBalanceAlertUSD()
	common.ApiSuccess(c, gin.H{
		"remain_usd":    b.RemainUSD,
		"used_usd":      b.UsedUSD,
		"used_known":    b.UsedKnown,
		"unlimited":     b.Unlimited,
		"source":        b.Source,
		"fetched_at":    b.FetchedAt,
		"threshold_usd": threshold,
		"low":           threshold > 0 && !b.Unlimited && b.RemainUSD < threshold,
	})
}
