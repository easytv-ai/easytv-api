package billingexpr

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"easytv-api/common"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"
	"github.com/tidwall/gjson"
)

// RunExpr compiles (with cache) and executes an expression string.
// The environment exposes:
//   - p, c             — prompt / completion tokens (auto-excluding separately-priced sub-categories)
//   - len              — total input context length for tier conditions (never reduced by sub-category exclusion)
//   - cr, cc, cc1h, cc12h — cache read / creation / creation-1h / creation-12h tokens
//   - tier(name, value) — trace callback that records which tier matched
//   - max, min, abs, ceil, floor — standard math helpers
//
// Time functions (hour/minute/weekday/month/day/holiday/workday) read the wall
// clock once per evaluation, so a single run always bills in one time period.
//
// Returns the resulting float64 quota (before group ratio) and a TraceResult
// with side-channel info captured by tier() during execution.
func RunExpr(exprStr string, params TokenParams) (float64, TraceResult, error) {
	return RunExprWithRequest(exprStr, params, RequestInput{})
}

func RunExprWithRequest(exprStr string, params TokenParams, request RequestInput) (float64, TraceResult, error) {
	return RunExprWithRequestAt(exprStr, params, request, time.Time{})
}

// RunExprWithRequestAt 与 RunExprWithRequest 相同，但把表达式里的「当前时刻」固定为 at
// （结算时可传请求完成时刻；测试用固定时钟复现时段边界）。at 为零值时取真实时钟。
func RunExprWithRequestAt(exprStr string, params TokenParams, request RequestInput, at time.Time) (float64, TraceResult, error) {
	prog, err := CompileFromCache(exprStr)
	if err != nil {
		return 0, TraceResult{}, err
	}
	return runProgram(prog, params, request, at)
}

// RunExprByHash is like RunExpr but accepts a pre-computed hash for the cache
// lookup, avoiding a redundant SHA-256 computation when the caller already
// holds BillingSnapshot.ExprHash.
func RunExprByHash(exprStr, hash string, params TokenParams) (float64, TraceResult, error) {
	return RunExprByHashWithRequest(exprStr, hash, params, RequestInput{})
}

func RunExprByHashWithRequest(exprStr, hash string, params TokenParams, request RequestInput) (float64, TraceResult, error) {
	return runExprByHashWithRequestAt(exprStr, hash, params, request, time.Time{})
}

func runExprByHashWithRequestAt(exprStr, hash string, params TokenParams, request RequestInput, at time.Time) (float64, TraceResult, error) {
	prog, err := CompileFromCacheByHash(exprStr, hash)
	if err != nil {
		return 0, TraceResult{}, err
	}
	return runProgram(prog, params, request, at)
}

func runProgram(prog *vm.Program, params TokenParams, request RequestInput, at time.Time) (float64, TraceResult, error) {
	trace := TraceResult{}
	headers := normalizeHeaders(request.Headers)
	now := at
	if now.IsZero() {
		now = time.Now()
	}

	var video VideoInput
	if request.Video != nil {
		video = *request.Video
	}

	// image_count 取值优先级：VideoInput.ImageCount（任务/图片请求由 relay 侧解析请求体）
	// 高于 TokenParams.ImageCount（文本请求路径显式传入）；都为 0 时按 1 处理。
	imageCount := params.ImageCount
	if video.ImageCount > 0 {
		imageCount = float64(video.ImageCount)
	}
	if imageCount < 1 {
		imageCount = 1
	}
	if imageCount > float64(MaxImageCount) {
		imageCount = float64(MaxImageCount)
	}
	imageCountInt := int(imageCount)

	// resolution(tier) 判命中；resolution_ratio(tier, value) 命中时返回 value。
	resolutionMatch, resolutionRatio := resolutionLookup(video.Resolution)

	env := map[string]interface{}{
		"p":     params.P,
		"c":     params.C,
		"len":   params.Len,
		"cr":    params.CR,
		"cc":    params.CC,
		"cc1h":  params.CC1h,
		"cc12h": params.CC12h,
		"img":   params.Img,
		"img_o": params.ImgO,
		"ai":    params.AI,
		"ao":    params.AO,
		// image_count：计费图片张数（按次图片模型按张放大）。表达式引用它时记录到 trace，
		// 供日志与快照展示；文本请求默认 1（乘 1 不改变金额）。
		"image_count": imageCount,
		// seconds：任务时长；未提供时取 VideoInput 默认（5），确保 seconds 型表达式不会算成 0。
		"seconds":          effectiveSeconds(video),
		"resolution":       resolutionMatch,
		"resolution_ratio": resolutionRatio,
		"has_video_input":  func() bool { return video.HasVideoInput },
		"has_image_input":  func() bool { return video.HasImageInput },
		"has_audio_input":  func() bool { return video.HasAudioInput },
		"has_audio_output": func() bool { return video.HasAudioOutput },
		"media_count":      func() float64 { return imageCount },
		// 图片输入/输出计量（qwen-image-3.0 usage）：
		// image_input_count / image_output_count 是张数，*_tier 是 1K=1 / 2K=2（未知=0）。
		"image_input_count":   float64(video.InputImageCount),
		"image_output_count":  float64(video.OutputImageCount),
		"image_input_tier":    imageTypeTier(video.InputImageType),
		"image_output_tier":   imageTypeTier(video.OutputImageType),
		"image_output_width":  video.OutputWidth,
		"image_output_height": video.OutputHeight,
		// vtps()：当前模型/分辨率的每秒 token 估算速率（VideoTokensPerSecond 覆盖优先，
		// 否则按宽×高×24/1024 官方公式）。供视频 token 计费表达式使用。
		"vtps": func() float64 { return videoTokensPerSecond(video) },
		// other(key)：读 adaptor 注入的 OtherRatios（size/n 等扁平倍率）；
		// 缺失或 <=0 时返回 1（乘 1 不改变金额，与旧路径"1 不参与相乘"一致）。
		"other": func(key string) float64 {
			v, ok := params.Other[strings.TrimSpace(key)]
			if !ok || v <= 0 {
				return 1
			}
			return v
		},
		"tier": func(name string, value float64) float64 {
			trace.MatchedTier = name
			trace.Cost = value
			if imageCountInt != 1 {
				count := imageCountInt
				trace.ImageCount = &count
			}
			return value
		},
		// fixed(amount)：按次计费。系数是 USD/次，内部乘 1e6 以便复用 v1 的
		// `exprOutput / 1e6 * QuotaPerUnit` 换算，结果恰为 amount × QuotaPerUnit（USD → quota）。
		// 同时把表达式标记为按次计费：预扣不乘 pre_consume_multiplier，结算不再按 token 重算。
		"fixed": func(amount float64) float64 {
			trace.BillingUnit = BillingUnitRequest
			price := amount
			trace.FixedPrice = &price
			return amount * 1_000_000
		},
		"header": func(key string) string {
			return headers[strings.ToLower(strings.TrimSpace(key))]
		},
		"param": func(path string) interface{} {
			path = strings.TrimSpace(path)
			if path == "" || len(request.Body) == 0 {
				return nil
			}
			result := gjson.GetBytes(request.Body, path)
			if !result.Exists() {
				return nil
			}
			return result.Value()
		},
		"has": func(source interface{}, substr string) bool {
			if source == nil || substr == "" {
				return false
			}
			return strings.Contains(fmt.Sprint(source), substr)
		},
		"hour":    func(tz string) int { return timeInZone(tz, now).Hour() },
		"minute":  func(tz string) int { return timeInZone(tz, now).Minute() },
		"weekday": func(tz string) int { return int(timeInZone(tz, now).Weekday()) },
		"month":   func(tz string) int { return int(timeInZone(tz, now).Month()) },
		"day":     func(tz string) int { return timeInZone(tz, now).Day() },
		// holiday / workday 读取中国法定节假日日历（见 holidays.go）：
		// holiday(tz) = 该时区的当天放假？workday(tz) = 周一至周五且不放假？
		"holiday": func(tz string) int { return holidayFlagAt(tz, now) },
		"workday": func(tz string) int { return workdayFlagAt(tz, now) },
		"max":     math.Max,
		"min":     math.Min,
		"abs":     math.Abs,
		"ceil":    math.Ceil,
		"floor":   math.Floor,
	}

	out, err := expr.Run(prog, env)
	if err != nil {
		return 0, trace, fmt.Errorf("expr run error: %w", err)
	}
	f, ok := out.(float64)
	if !ok {
		return 0, trace, fmt.Errorf("expr result is %T, want float64", out)
	}
	if trace.Cost > 0 {
		trace.CostMultiplier = f / trace.Cost
	} else {
		trace.CostMultiplier = 1.0
	}
	return f, trace, nil
}

// DefaultVideoSeconds 是任务时长缺失时的兜底秒数，与旧路径（adaptor 注入
// OtherRatios["seconds"] / resolveTaskSubmitSeconds）保持一致。
const DefaultVideoSeconds = 5

// MaxImageCount 是单次请求可计费的图片张数上限（与 dto.MaxImageN 对齐），
// 防止表达式被超大张数放大成异常金额。
const MaxImageCount = 128

// effectiveSeconds 返回计费秒数：显式秒数 > 0 时用它，否则取默认 5 秒。
func effectiveSeconds(video VideoInput) float64 {
	if video.Seconds > 0 {
		return video.Seconds
	}
	return DefaultVideoSeconds
}

// resolution 与 resolution_ratio 是请求分辨率查询函数（expr-lang 不支持重载，
// 因此拆成两个名字）：
//
//	resolution("720p")        → bool：请求分辨率是否命中该档（含 default 容忍匹配）
//	resolution_ratio("720p", 1.75) → float64：命中返回该档系数，未命中返回 0
//
// 守卫写法用 resolution(...) 判命中，避免把 0 当哨兵值——档位系数本身允许为 0
// （免费档）时哨兵会误判。
func resolutionLookup(resolution string) (func(string) bool, func(string, float64) float64) {
	candidates := []string{}
	if strings.TrimSpace(resolution) != "" {
		candidates = resolutionCandidates(normalizeResolutionKey(resolution))
	}
	match := func(tier string) bool {
		t := normalizeResolutionKey(tier)
		if t == "" {
			return false
		}
		for _, cand := range candidates {
			if cand == t {
				return true
			}
		}
		return false
	}
	ratio := func(tier string, value float64) float64 {
		if !match(tier) {
			return 0
		}
		return value
	}
	return match, ratio
}

// normalizeResolutionKey 统一分辨率档位写法：小写、去空白，并把尺寸分隔符
// `*` / `×` 归一为 `x`（图片 size 常见 1024*1024，表达式里通常写 1024x1024）。
func normalizeResolutionKey(value string) string {
	s := strings.ToLower(strings.TrimSpace(value))
	s = strings.ReplaceAll(s, "×", "x")
	s = strings.ReplaceAll(s, "*", "x")
	s = strings.ReplaceAll(s, " ", "")
	return s
}

// imageTypeTier 把图片计量档位（qima_input_1k / qima_output_2k / "1k" / "2k"）
// 归一成 1 / 2；未知返回 0，表达式里用三元兜底到 1K 价。
func imageTypeTier(imageType string) float64 {
	t := strings.ToLower(strings.TrimSpace(imageType))
	switch {
	case strings.HasSuffix(t, "_1k") || t == "1k":
		return 1
	case strings.HasSuffix(t, "_2k") || t == "2k":
		return 2
	default:
		return 0
	}
}

// resolutionCandidates 生成分辨率的容忍匹配候选：
// 原始值 → 去掉 "p" → 补上 "p" → "default"（空分辨率时只剩 "default"）。
func resolutionCandidates(resolution string) []string {
	if resolution == "" {
		return []string{"default"}
	}
	candidates := []string{resolution}
	if strings.HasSuffix(resolution, "p") {
		candidates = append(candidates, strings.TrimSuffix(resolution, "p"))
	} else {
		candidates = append(candidates, resolution+"p")
	}
	return append(candidates, "default")
}

// VideoEstimateDefaultFrameRate / VideoEstimateTokenDivisor 是官方视频 token 估算公式的
// 帧率与分母：tokens/秒 = 宽 × 高 × 帧率 / 1024（与 relay/common.EstimateVideoTaskTokens 一致）。
const (
	VideoEstimateDefaultFrameRate = 24.0
	VideoEstimateTokenDivisor     = 1024.0
)

// resolutionVideoPixelAreas 标准分辨率档位 → 像素面积（与 relay/common 同一张表）。
var resolutionVideoPixelAreas = map[string]float64{
	"480p":  854 * 480,
	"720p":  1280 * 720,
	"1080p": 1920 * 1080,
	"2k":    2560 * 1440,
	"4k":    3840 * 2160,
}

// resolutionVideoTierOrder 分辨率档位由低到高（缺分辨率时按最高档保守兜底）。
var resolutionVideoTierOrder = []string{"480p", "720p", "1080p", "2k", "4k"}

// VideoEstimateInputVideoSeconds 输入视频时长缺失时的保守折算（秒），
// 与 relay/common.EstimateVideoTaskTokens 同口径。
const VideoEstimateInputVideoSeconds = 5.0

// VideoBillingTokens 计算视频快照对应的计费 token 数（官方公式口径）：
// 每秒 token 速率 × 计费秒数（显式秒数 > 0，否则默认 5）+ 输入媒体折算
// （输入视频按保守 5s；输入图片按 1 帧）。
//
// 仅供日志展示「该分辨率/时长下最终消耗的 token 数」（对齐七牛云用量列的 tokens），
// 不参与实际扣费——扣费以表达式输出为准。与 relay/common.EstimateVideoTaskTokens 同一
// 公式，但用提交时冻结进任务上下文的快照求值，结算阶段无需再读模型配置。
func VideoBillingTokens(video VideoInput) int {
	rate := videoTokensPerSecond(video)
	if rate <= 0 {
		return 0
	}
	tokens := math.Ceil(effectiveSeconds(video) * rate)
	if video.HasVideoInput {
		tokens += math.Ceil(VideoEstimateInputVideoSeconds * rate)
	} else if video.HasImageInput {
		tokens += math.Ceil(rate / VideoEstimateDefaultFrameRate)
	}
	if tokens <= 0 {
		return 0
	}
	return int(tokens)
}

// videoTokensPerSecond 解析 vtps()：优先按分辨率覆盖表 → 单值覆盖 → 官方公式
// （宽×高×帧率/1024）。分辨率未识别时取该模型已配置的最高档，再退 1080p 兜底，
// 与 relay/common.resolveVideoPixelArea 的保守策略一致。
func videoTokensPerSecond(video VideoInput) float64 {
	for _, cand := range resolutionCandidates(strings.ToLower(strings.TrimSpace(video.Resolution))) {
		if v, ok := video.VideoTokensPerSecondByResolution[cand]; ok && v > 0 {
			return v
		}
	}
	if video.VideoTokensPerSecond > 0 {
		return video.VideoTokensPerSecond
	}
	area := videoPixelArea(video)
	return area * VideoEstimateDefaultFrameRate / VideoEstimateTokenDivisor
}

// videoPixelArea 解析估算用的像素面积：显式尺寸串 → 标准档位 → 该模型已配置最高档 → 1080p。
func videoPixelArea(video VideoInput) float64 {
	raw := strings.ToLower(strings.TrimSpace(video.Resolution))
	if w, h, ok := parseExplicitSize(raw); ok {
		return float64(w) * float64(h)
	}
	if area, ok := resolutionVideoPixelAreas[raw]; ok {
		return area
	}
	// 去/加 "p" 后缀再试一次（"720" → "720p"）
	if strings.HasSuffix(raw, "p") {
		if area, ok := resolutionVideoPixelAreas[strings.TrimSuffix(raw, "p")]; ok {
			return area
		}
	} else if area, ok := resolutionVideoPixelAreas[raw+"p"]; ok {
		return area
	}

	configured := make(map[string]bool, len(video.ConfiguredResolutionTiers))
	for _, tier := range video.ConfiguredResolutionTiers {
		configured[strings.ToLower(strings.TrimSpace(tier))] = true
	}
	for i := len(resolutionVideoTierOrder) - 1; i >= 0; i-- {
		if configured[resolutionVideoTierOrder[i]] {
			return resolutionVideoPixelAreas[resolutionVideoTierOrder[i]]
		}
	}
	return resolutionVideoPixelAreas["1080p"]
}

// parseExplicitSize 解析显式尺寸串（"1280x720"、"1280*720"）为宽高。
func parseExplicitSize(raw string) (int, int, bool) {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" || !strings.ContainsAny(raw, "x*") {
		return 0, 0, false
	}
	raw = strings.ReplaceAll(raw, "*", "x")
	parts := strings.SplitN(raw, "x", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	w, errW := strconv.Atoi(strings.TrimSpace(parts[0]))
	h, errH := strconv.Atoi(strings.TrimSpace(parts[1]))
	if errW != nil || errH != nil || w <= 0 || h <= 0 {
		return 0, 0, false
	}
	return w, h, true
}

// timeInZone 把一次求值的统一时刻 at 换算到指定时区；时区为空或非法时退回 UTC。
func timeInZone(tz string, at time.Time) time.Time {
	tz = strings.TrimSpace(tz)
	if tz == "" {
		return at.UTC()
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		warnUnknownTimezone(tz)
		return at.UTC()
	}
	return at.In(loc)
}

var warnedTimezones sync.Map

// warnUnknownTimezone 时区加载失败会静默退回 UTC，等于把峰谷时段整体平移，
// 所以这里打一条（每个时区名一次）错误日志，便于发现写错的时区。
func warnUnknownTimezone(tz string) {
	if _, loaded := warnedTimezones.LoadOrStore(tz, struct{}{}); loaded {
		return
	}
	common.SysError(fmt.Sprintf(
		"[billingexpr] 时区 %q 无法加载（宿主机缺少 tzdata？），时段判断已退回 UTC；请改正表达式里的时区名",
		tz,
	))
}

func normalizeHeaders(headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return map[string]string{}
	}
	normalized := make(map[string]string, len(headers))
	for key, value := range headers {
		k := strings.ToLower(strings.TrimSpace(key))
		v := strings.TrimSpace(value)
		if k == "" || v == "" {
			continue
		}
		normalized[k] = v
	}
	return normalized
}
