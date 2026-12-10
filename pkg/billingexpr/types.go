package billingexpr

import (
	"crypto/sha256"
	"fmt"
)

type RequestInput struct {
	Headers map[string]string
	Body    []byte
	// Video 是非文本请求（异步任务/视频/图片）的计费上下文。仅当表达式引用了
	// seconds/resolution/has_video_input/vtps 等视频变量时才需要填充；
	// 文本请求留 nil 即可，此时这些变量取安全默认值（seconds=0、resolution=""）。
	Video *VideoInput
}

// BillingUnit 表示表达式最终定价的单位：按 token（默认）还是按次（fixed()）。
type BillingUnit string

const (
	BillingUnitToken   BillingUnit = "token"
	BillingUnitRequest BillingUnit = "request"
)

// VideoInput 是任务类请求的计费上下文快照。
// 预扣时由 relay 侧从请求体/adaptor 推断（与旧路径同一套判定函数），
// 结算时从 BillingSnapshot 复用同一份快照，保证预扣与结算同源。
type VideoInput struct {
	// Seconds 计费时长（秒）。沿用旧路径优先级：OtherRatios["seconds"] > duration > seconds 字符串 > 默认 5。
	Seconds float64 `json:"seconds"`
	// Resolution 请求分辨率档（480p/720p/1080p/2k/4k 或原始 "1280x720"）；空 = 未知。
	Resolution string `json:"resolution,omitempty"`
	// 内容因子开关，与旧路径 DetectTaskMediaFactors 判定一致。
	HasVideoInput  bool `json:"has_video_input,omitempty"`
	HasImageInput  bool `json:"has_image_input,omitempty"`
	HasAudioInput  bool `json:"has_audio_input,omitempty"`
	HasAudioOutput bool `json:"has_audio_output,omitempty"`
	// ImageCount 输入图片张数（>=1 时才作为 image_count 参与计费）。
	ImageCount int `json:"image_count,omitempty"`
	// 图片请求的输入/输出计量（qwen-image-3.0 原生/兼容接口的 usage）：
	// 输入按张计费时用 InputImageCount + InputImageType，输出用 OutputImageCount + OutputImageType。
	// 预扣时可按请求估算，结算时用上游 usage 覆盖。
	InputImageCount  int     `json:"input_image_count,omitempty"`
	InputImageType   string  `json:"input_image_type,omitempty"`
	OutputImageCount int     `json:"output_image_count,omitempty"`
	OutputImageType  string  `json:"output_image_type,omitempty"`
	OutputWidth      float64 `json:"output_width,omitempty"`
	OutputHeight     float64 `json:"output_height,omitempty"`
	// VideoTokensPerSecond 每秒 token 估算覆盖（模型@分辨率解析结果）。0 = 按官方公式估算。
	VideoTokensPerSecond float64 `json:"video_tokens_per_second,omitempty"`
	// VideoTokensPerSecondByResolution "分辨率档 → tokens/秒" 覆盖表（用于 vtps() 按档取值）。
	VideoTokensPerSecondByResolution map[string]float64 `json:"video_tokens_per_second_by_resolution,omitempty"`
	// ConfiguredResolutionTiers 该模型已配置的分辨率档（video_ratio / 每秒 token 覆盖的键）。
	// vtps() 在分辨率未识别时按这些档取最高档兜底（与 relay/common 的保守估算一致）。
	ConfiguredResolutionTiers []string `json:"configured_resolution_tiers,omitempty"`
}

// TokenParams holds all token dimensions passed into an Expr evaluation.
// Fields beyond P and C are optional — when absent they default to 0,
// which means cache-unaware expressions keep working unchanged.
type TokenParams struct {
	P     float64 // prompt tokens (text) — auto-excludes sub-categories priced separately
	C     float64 // completion tokens (text) — auto-excludes sub-categories priced separately
	Len   float64 // total input context length for tier conditions (non-Claude: raw prompt_tokens; Claude: text + cache read + cache creation)
	CR    float64 // cache read (hit) tokens
	CC    float64 // cache creation tokens (5-min TTL for Claude, generic for others)
	CC1h  float64 // cache creation tokens — 1-hour TTL (Claude only)
	CC12h float64 // cache creation tokens — 12-hour TTL (OpenAI only)
	Img   float64 // image input tokens
	ImgO  float64 // image output tokens
	AI    float64 // audio input tokens
	AO    float64 // audio output tokens
	// ImageCount 计费用图片张数（image_count 变量）。<=0 时表达式里按 1 处理。
	ImageCount float64
	// Other 供 other(key) 读取的运行时倍率表（adaptor 注入的 OtherRatios）。
	// 旧路径的扁平乘数（video_ratio/size/n 等）通过它暴露给表达式，避免二次相乘。
	Other map[string]float64
}

// TraceResult holds side-channel info captured by the tier() function
// during Expr execution. This replaces the old Breakdown mechanism —
// the Expr itself is the single source of truth for billing logic.
type TraceResult struct {
	MatchedTier    string  `json:"matched_tier"`
	Cost           float64 `json:"cost"`            // tier() 内部的基础费用（$/M tokens，倍率前）
	CostMultiplier float64 `json:"cost_multiplier"` // 最终费用 / 基础费用，即外层请求规则倍率（峰谷等）
	// BillingUnit 由 fixed() 标记：按次计费（request）时预扣不乘 pre_consume_multiplier，
	// 结算也不再按 token 兜真；默认（token）表示系数是 $/1M tokens 的价格。
	BillingUnit BillingUnit `json:"billing_unit,omitempty"`
	// FixedPrice 按次计费时的固定单价（USD/次），仅用于日志与快照展示。
	FixedPrice *float64 `json:"fixed_price,omitempty"`
	// ImageCount 表达式实际使用的图片张数（image_count），用于日志与快照。
	ImageCount *int `json:"image_count,omitempty"`
}

// BillingSnapshot captures billing state at pre-consume time. Expression and
// request fields stay frozen; group-dependent fields are refreshed before an
// auto-group retry and settlement. It is fully serializable and contains no
// compiled program pointers.
type BillingSnapshot struct {
	BillingMode               string  `json:"billing_mode"`
	ModelName                 string  `json:"model_name"`
	ExprString                string  `json:"expr_string"`
	ExprHash                  string  `json:"expr_hash"`
	GroupRatio                float64 `json:"group_ratio"`
	EstimatedPromptTokens     int     `json:"estimated_prompt_tokens"`
	EstimatedCompletionTokens int     `json:"estimated_completion_tokens"`
	EstimatedQuotaBeforeGroup float64 `json:"estimated_quota_before_group"`
	EstimatedQuotaAfterGroup  int     `json:"estimated_quota_after_group"`
	EstimatedTier             string  `json:"estimated_tier"`
	EstimatedCostMultiplier   float64 `json:"estimated_cost_multiplier,omitempty"`
	EstimatedBaseCost         float64 `json:"estimated_base_cost,omitempty"`
	QuotaPerUnit              float64 `json:"quota_per_unit"`
	ExprVersion               int     `json:"expr_version"`
	// CurrencyRate 预扣时冻结的站点汇率（1 USD = X 人民币），仅 v2（人民币计价）使用。
	// 0 或 1 表示无换算（USD 口径），因此 v2 表达式在 USD 站点上等价于 v1。
	// 冻结的原因：异步任务在轮询阶段才结算，汇率刷新任务（默认每小时）
	// 会改 USDExchangeRate；不冻结会让同一单的预扣与结算口径不一致。
	CurrencyRate float64 `json:"currency_rate,omitempty"`
	// EffectiveDiscount 模型折扣乘数（0~1）。0 视为未配置，等价于 1.0。
	// quotaConversion 中在 `exprOutput / 1_000_000 * QuotaPerUnit` 之后乘 EffectiveDiscount，
	// 保证 pre-consume 与 settlement 阶段数值一致。
	// 优先级：UsedChannelDiscount 非 nil 时 > EffectiveDiscount。
	EffectiveDiscount float64 `json:"effective_discount,omitempty"`
	// UsedChannelDiscount 渠道级折扣覆盖（0~1）。nil 时回退到 EffectiveDiscount。
	UsedChannelDiscount *float64 `json:"used_channel_discount,omitempty"`
	// 限时折扣（模型促销活动）快照：预扣时按请求时刻判定并冻结。实际乘算已并入
	// EffectiveDiscount；这些字段仅供日志展示（other.limited_discount_*）。nil = 未命中。
	LimitedDiscountRate *float64 `json:"limited_discount_rate,omitempty"`
	LimitedDiscountName string   `json:"limited_discount_name,omitempty"`
	LimitedDiscountEnd  int64    `json:"limited_discount_end,omitempty"`
	// PreConsumeMultiplier 预扣水位系数（quota_setting.pre_consume_multiplier）。
	// 只作用于按 token 计价的表达式（BillingUnit != request），按次计费不乘。
	PreConsumeMultiplier float64 `json:"pre_consume_multiplier,omitempty"`
	// EstimatedBillingUnit 预扣时表达式标记的计费单位，结算时用于判断是否按 token 兜真。
	EstimatedBillingUnit BillingUnit `json:"estimated_billing_unit,omitempty"`
	// EstimatedFixedPrice 按次计费时的固定单价（USD/次），仅用于日志展示。
	EstimatedFixedPrice *float64 `json:"estimated_fixed_price,omitempty"`
	// EstimatedImageCount 表达式引用的图片张数（image_count），nil = 表达式未使用该变量。
	EstimatedImageCount *int `json:"estimated_image_count,omitempty"`
	// Video 任务类请求的计费上下文快照；结算时复用，保证 seconds/resolution/
	// 内容因子/每秒 token 估算在预扣与结算两侧完全一致。
	Video *VideoInput `json:"video,omitempty"`
}

// TieredResult holds everything needed after running tiered settlement.
type TieredResult struct {
	ActualQuotaBeforeGroup float64 `json:"actual_quota_before_group"`
	ActualQuotaAfterGroup  int     `json:"actual_quota_after_group"`
	MatchedTier            string  `json:"matched_tier"`
	CrossedTier            bool    `json:"crossed_tier"`
	CostMultiplier         float64 `json:"cost_multiplier"` // 请求规则倍率（峰谷等），= 最终费用 / tier 基础费用
	BaseCost               float64 `json:"base_cost"`       // tier 内部基础费用（表达式货币/1M tokens，倍率前；v1=USD，v2=CNY）
	// BillingUnit 本次求值标记的计费单位；request 时调用方不应再按 token 重算。
	BillingUnit BillingUnit `json:"billing_unit,omitempty"`
	// FixedPrice / ImageCount 透传自 TraceResult，写日志用。
	FixedPrice *float64 `json:"fixed_price,omitempty"`
	ImageCount *int     `json:"image_count,omitempty"`
}

// ExprHashString returns the SHA-256 hex digest of an expression string.
func ExprHashString(expr string) string {
	h := sha256.Sum256([]byte(expr))
	return fmt.Sprintf("%x", h)
}
