package providers

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"easytv-api/model"
	"easytv-api/pkg/billingexpr"
	"easytv-api/setting"
	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/parser"
)

// 费率表用于报价，最终成本读取单次账单。每一档都用网关求值器逐维探测，保留显式零价。
func tokenRates(expr string, factor float64, at time.Time) map[string]float64 {
	used := billingexpr.UsedVars(expr)
	out := map[string]float64{}
	for k, p := range map[string]billingexpr.TokenParams{
		"p": {P: 1}, "c": {C: 1}, "cr": {CR: 1}, "cc": {CC: 1}, "cc1h": {CC1h: 1}, "cc12h": {CC12h: 1}, "ai": {AI: 1}, "ao": {AO: 1}, "img": {Img: 1}, "img_o": {ImgO: 1},
	} {
		if !used[k] {
			continue
		}
		v, _, err := billingexpr.RunExprWithRequestAt(expr, p, billingexpr.RequestInput{}, at)
		if err != nil || v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			return nil
		}
		out[k] = roundTo(v*factor, 9)
	}
	return out
}
func tokenTiers(expr string, factor float64) []model.TokenTier {
	_, body := billingexpr.ParseExprVersion(expr)
	tree, err := parser.Parse(body)
	if err != nil {
		return nil
	}
	var out []model.TokenTier
	// 保持条件的原始顺序，命中首档即结束。
	n := tree.Node
	for {
		branch, ok := n.(*ast.ConditionalNode)
		if !ok {
			break
		}
		cond := branch.Cond.String()
		if strings.ContainsAny(cond, "\"'") || len(out) >= 32 {
			return nil
		}
		rates := tokenRates(branch.Exp1.String(), factor, pricingSampleTime)
		if len(rates) == 0 {
			return nil
		}
		out = append(out, model.TokenTier{When: cond, Rates: rates})
		n = branch.Exp2
	}
	last := expr
	if len(out) > 0 {
		last = n.String()
	}
	rates := tokenRates(last, factor, pricingSampleTime)
	if len(rates) == 0 {
		return nil
	}
	return append(out, model.TokenTier{Rates: rates})
}

func applyTokenQuote(out *GatewayModel, m gatewayPricingModel, group float64) bool {
	expr := strings.TrimSpace(m.BillingExpr)
	tiered := strings.EqualFold(strings.TrimSpace(m.BillingMode), "tiered_expr")
	if !tiered && (m.QuotaType < 0 || m.QuotaType > 2 || expr != "") {
		out.Warning = "网关报价口径不明确，请手动定价"
		return true
	}
	if !tiered && m.QuotaType != 0 {
		return false
	}
	if tiered && expr == "" {
		out.Warning = "网关未返回计费表达式"
		return true
	}
	if tiered {
		vars := billingexpr.UsedVars(expr)
		if !vars["p"] && !vars["c"] && !vars["ai"] && !vars["ao"] && !vars["cr"] && !vars["cc"] && !vars["cc1h"] && !vars["cc12h"] && !vars["img"] && !vars["img_o"] {
			return false
		}
		if out.Type == model.TaskTypeAudio {
			v := audioLinearVariable(expr)
			if v == "seconds" || (v == "p" && (strings.Contains(strings.ToLower(m.Model), "tts") || containsSpeechEndpoint(m.Endpoints))) {
				return false
			}
		}
	}
	out.Unit = model.PriceUnitMillionTokens
	usd := setting.GetPricingUsdRate()
	if usd <= 0 || group <= 0 {
		out.Warning = "缺少有效汇率或分组倍率"
		return true
	}
	q := model.TokenPricing{Group: group, Discount: m.publicDiscount(), USD: usd, Currency: "USD"}
	factor := group * q.Discount / pointsPriceCNY
	if tiered {
		q.Expr = expr
		out.BillingExpr = expr
		version, _ := billingexpr.ParseExprVersion(expr)
		if version == billingexpr.DefaultExprVersion {
			factor *= usd
		} else {
			q.Currency = "CNY"
		}
		q.Tiers = tokenTiers(expr, factor)
		if strings.Contains(expr, "hour(") && len(q.Tiers) > 0 {
			// 从同一工作日的 24 次求值中提取实际窗口，不把所有模型都当作工作日加价。
			var windows []string
			base := q.Tiers[0].Rates
			start := -1
			for hour := 0; hour <= 24; hour++ {
				multiple := 1.0
				if hour < 24 {
					current := tokenRates(expr, factor, pricingSampleTime.Add(time.Duration(hour-3)*time.Hour))
					for key, rate := range base {
						if rate > 0 {
							multiple = math.Max(multiple, current[key]/rate)
						}
					}
				}
				if multiple > 1 && start < 0 {
					start = hour
				}
				if multiple <= 1 && start >= 0 {
					windows = append(windows, fmt.Sprintf("%02d:00–%02d:00", start, hour))
					start = -1
				}
				if multiple > 1 {
					q.Peak = roundTo(math.Max(q.Peak, multiple), 6)
				}
			}
			q.PeakHours = strings.Join(windows, " / ")
			q.Workday = strings.Contains(expr, "workday(")
		}
		q.AudioExclusive = strings.Contains(strings.ReplaceAll(expr, " ", ""), "ao>0?0:1")
	} else {
		in := m.ModelRatio * 2 * usd * factor
		rates := map[string]float64{"p": roundTo(in, 9), "c": roundTo(in*m.CompletionRatio, 9)}
		for k, r := range map[string]*float64{"cr": m.CacheRatio, "cc": m.CreateCacheRatio, "ai": m.AudioRatio, "img": m.ImageRatio} {
			if r != nil {
				rates[k] = roundTo(in*(*r), 9)
			}
		}
		if m.AudioCompletionRatio != nil && m.AudioRatio != nil {
			rates["ao"] = roundTo(rates["ai"]*(*m.AudioCompletionRatio), 9)
		}
		q.Tiers = []model.TokenTier{{Rates: rates}}
	}
	// 按 10 万输入和 1 万输出给出预扣上限，包含峰值。只收实际费用，不超出显示的上限。
	var maxPoints float64
	for _, tier := range q.Tiers {
		var input, output float64
		for k, v := range tier.Rates {
			if v < 0 || math.IsInf(v, 0) || math.IsNaN(v) {
				out.Warning = "无效 Token 费率"
				return true
			}
			if k == "c" || k == "ao" || k == "img_o" {
				output = math.Max(output, v)
			} else {
				input = math.Max(input, v)
			}
		}
		maxPoints = math.Max(maxPoints, (input*.1+output*.01)*math.Max(1, q.Peak))
	}
	if maxPoints <= 0 || maxPoints > 1000000 {
		out.Warning = "Token 报价缺失或无法自动换算，请手动定价"
		if q.Discount == 0 {
			out.Warning = "网关明确免费，请确认平台售价"
		}
		return true
	}
	raw, err := json.Marshal(q)
	if err != nil {
		out.Warning = "无效 Token 报价"
		return true
	}
	out.TokenPricing = string(raw)
	out.SuggestPoints = max(1, ceilPoints(maxPoints))
	out.Estimate = "按百万 Token 分项报价，按网关实际账单结算，积分为单次预扣上限"
	return true
}
func containsSpeechEndpoint(endpoints []string) bool {
	for _, ep := range endpoints {
		if ep == "audio-speech" {
			return true
		}
	}
	return false
}

// 管理端只提交模型名，导入前重新核验公开报价；重复条目不参与自动定价。
func GatewayTokenQuotes() (map[string]GatewayModel, error) {
	body, err := readGatewayPricing(setting.GetGatewayBaseUrl())
	if err != nil {
		return nil, err
	}
	out := map[string]GatewayModel{}
	for _, m := range body.Data {
		if _, found := out[m.Model]; found {
			out[m.Model] = GatewayModel{}
			continue
		}
		if typ := inferGatewayType(m.Category, m.Endpoints, m.Model); typ == model.TaskTypeAudio || typ == model.TaskTypeText {
			out[m.Model] = buildGatewayModel(m, defaultGroupRatio(*body), false)
		}
	}
	return out, nil
}
