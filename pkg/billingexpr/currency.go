package billingexpr

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/parser"
)

// 表达式货币口径换算（v1 USD ↔ v2 CNY）。
//
// 背景：v2: 前缀表达式的价格系数是 CNY/1M（或 CNY/次、CNY/秒），v1 是 USD 口径。
// 跨平台同步（国内 CNY 站 ↔ 海外 USD 站）时，同一份定价需要换算口径，
// 否则目标端展示与录入口径错乱（结算侧虽然自洽，但管理端会按错误币种回显）。
//
// 换算不能盲目缩放所有数字字面量：表达式里存在大量**无量纲**数字——
//   - 门控/规则乘数三元：`(ao > 0 ? 0 : 1)`、`(has(header("x"), "y") ? 6 : 1)`
//   - 分辨率/媒体倍率：`resolution_ratio("720p", 0.8)`、`(has_image_input() ? 0.78 * media_count() : 1)`
//   - 分档条件阈值：`len > 200000 ? ... : ...`、`hour("Asia/Shanghai") >= 9`
//
// 只有**价格系数**（tier/fixed 的价格体、加法项系数、乘法链里的裸数字系数）参与换算。
// 实现方式：expr-lang AST 上做「单位上下文传播」，只重写价格系数位的数字字面量
// （按源码偏移精确替换，其余字节原样保留），随后用多样本向量自检——
// 换算后表达式的输出必须恰好等于原表达式输出 × scale，任何多缩/漏缩都会被拒。
// 自检失败或遇到无法判定单位的语法时返回错误，由调用方降级（原样导入 + 警告）。

// currencySigDigits 是换算后系数保留的有效数字位数。9 位足够消除
// float64 乘除噪音（0.8/7.3*7.3 → 0.8），又远低于计费精度需求。
const currencySigDigits = 9

// ConvertExprCurrency 把表达式换算到 targetVersion 的货币口径。
//
//	targetVersion: DefaultExprVersion(1, USD, 无前缀) 或 ExprVersionCNY(2, CNY, v2: 前缀)
//	fx:            USD→CNY 汇率（必须 > 0）。v2→v1 时价格系数 ÷fx；v1→v2 时 ×fx。
//	               调用方决定取源端还是目标端汇率（同步语义见 controller/sync_pull.go）。
//
// 口径已一致时原样返回（含显式 v1: 前缀形态）。空串原样返回。
// 无法安全换算（解析失败、未知语法、自检不过）时返回 error，绝不返回可疑结果。
func ConvertExprCurrency(exprStr string, targetVersion int, fx float64) (string, error) {
	trimmed := strings.TrimSpace(exprStr)
	if trimmed == "" {
		return exprStr, nil
	}
	if targetVersion != DefaultExprVersion && targetVersion != ExprVersionCNY {
		return "", fmt.Errorf("货币换算：未知目标版本 %d", targetVersion)
	}
	if fx <= 0 || math.IsNaN(fx) || math.IsInf(fx, 0) {
		return "", fmt.Errorf("货币换算：汇率必须为正数（got %v）", fx)
	}
	version, body := ParseExprVersion(trimmed)
	if version == targetVersion {
		return exprStr, nil
	}
	scale := fx
	if targetVersion == DefaultExprVersion {
		scale = 1 / fx
	}

	tree, err := parser.Parse(body)
	if err != nil {
		return "", fmt.Errorf("货币换算：表达式解析失败: %w", err)
	}
	w := &currencyWalker{scale: scale}
	w.walk(tree.Node, ctxCurrency, false)
	if w.err != nil {
		return "", w.err
	}
	convertedBody, err := applyLiteralEdits(body, w.edits)
	if err != nil {
		return "", err
	}
	converted := convertedBody
	if targetVersion == ExprVersionCNY {
		converted = "v2:" + convertedBody
	}
	if err := assertCurrencyConversionEquivalent(trimmed, converted, scale); err != nil {
		return "", err
	}
	return converted, nil
}

// ---------------------------------------------------------------------------
// AST 单位上下文传播
// ---------------------------------------------------------------------------

type unitContext int

const (
	// ctxCurrency 表示子树求值结果是货币金额（换算时需要缩放其中的价格系数）。
	ctxCurrency unitContext = iota
	// ctxDimensionless 表示子树是无量纲倍率/计数/条件（其中的数字一律不缩放）。
	ctxDimensionless
)

type literalEdit struct {
	from int
	to   int
	text string
}

type currencyWalker struct {
	scale float64
	edits []literalEdit
	err   error
}

// walk 按单位上下文递归。multOperand 标记当前节点是否是 `*` `/` 的直接操作数：
// 乘法链里的条件节点按「门控/规则乘数」处理（分支无量纲），这是生成器的标准形态
// （`(has_video_input() ? ratio * media_count() : 1)`、`(cond ? n : 1)`）。
func (w *currencyWalker) walk(n ast.Node, ctx unitContext, multOperand bool) {
	if w.err != nil || n == nil {
		return
	}
	switch node := n.(type) {
	case *ast.IntegerNode:
		if ctx == ctxCurrency {
			w.record(node.Location().From, node.Location().To, float64(node.Value))
		}
	case *ast.FloatNode:
		if ctx == ctxCurrency {
			w.record(node.Location().From, node.Location().To, node.Value)
		}
	case *ast.NilNode, *ast.BoolNode, *ast.StringNode, *ast.BytesNode,
		*ast.IdentifierNode, *ast.PointerNode, *ast.MemberNode, *ast.ChainNode:
		// 不含可缩放的数字字面量。
	case *ast.UnaryNode:
		if node.Operator == "!" || node.Operator == "not" {
			w.walk(node.Node, ctxDimensionless, false)
		} else {
			w.walk(node.Node, ctx, multOperand)
		}
	case *ast.BinaryNode:
		w.walkBinary(node, ctx)
	case *ast.ConditionalNode:
		w.walk(node.Cond, ctxDimensionless, false)
		branch := ctx
		if multOperand && ctx == ctxCurrency {
			// 乘法操作数位置的三元 = 门控/倍率选择器，分支是无量纲乘数。
			branch = ctxDimensionless
		}
		w.walk(node.Exp1, branch, false)
		w.walk(node.Exp2, branch, false)
	case *ast.CallNode:
		w.walkCall(node, ctx)
	default:
		// 数组/映射/切片/索引/let/sequence/builtin 等非常规计费语法：
		// 无量纲上下文里无所谓；货币上下文里含数字字面量则拒绝换算。
		if ctx == ctxCurrency && containsNumericLiteral(n) {
			w.err = fmt.Errorf("货币换算：%T 语法无法安全判定数字字面量的单位，拒绝自动换算（请人工处理该表达式）", n)
		}
	}
}

func (w *currencyWalker) walkBinary(node *ast.BinaryNode, ctx unitContext) {
	switch node.Operator {
	case "+", "-", "??":
		w.walk(node.Left, ctx, false)
		w.walk(node.Right, ctx, false)
	case "*", "/", "%":
		w.walk(node.Left, ctx, true)
		w.walk(node.Right, ctx, true)
	case "^":
		if ctx == ctxCurrency && (containsNumericLiteral(node.Left) || containsNumericLiteral(node.Right)) {
			w.err = fmt.Errorf("货币换算：幂运算无法安全换算单位，拒绝自动换算（请人工处理该表达式）")
			return
		}
		w.walk(node.Left, ctxDimensionless, false)
		w.walk(node.Right, ctxDimensionless, false)
	case "==", "!=", "<", ">", "<=", ">=", "&&", "||", "and", "or", "not",
		"in", "not in", "matches", "contains", "startsWith", "endsWith":
		// 比较/逻辑运算的结果是布尔，操作数一律按无量纲处理
		// （分档阈值 `len > 200000`、时段条件 `hour(...) >= 9` 都落在这里）。
		w.walk(node.Left, ctxDimensionless, false)
		w.walk(node.Right, ctxDimensionless, false)
	case "..":
		w.walk(node.Left, ctxDimensionless, false)
		w.walk(node.Right, ctxDimensionless, false)
	default:
		if ctx == ctxCurrency && (containsNumericLiteral(node.Left) || containsNumericLiteral(node.Right)) {
			w.err = fmt.Errorf("货币换算：未知运算符 %q 无法安全判定单位，拒绝自动换算", node.Operator)
			return
		}
		w.walk(node.Left, ctxDimensionless, false)
		w.walk(node.Right, ctxDimensionless, false)
	}
}

// walkCall 按函数注册表决定各参数的单位上下文（与 run.go 的 env 一一对应）。
func (w *currencyWalker) walkCall(node *ast.CallNode, ctx unitContext) {
	callee, ok := node.Callee.(*ast.IdentifierNode)
	if !ok {
		if ctx == ctxCurrency && containsNumericLiteral(node) {
			w.err = fmt.Errorf("货币换算：非常规函数调用无法安全判定单位，拒绝自动换算")
		}
		return
	}
	switch callee.Value {
	case "tier":
		// tier(name, value)：name 是字符串档位名，value 是价格体（恒为货币，
		// 不随外层上下文降级——门控三元里的 tier 分支同样要缩放）。
		for i, arg := range node.Arguments {
			if i == 0 {
				w.walk(arg, ctxDimensionless, false)
			} else {
				w.walk(arg, ctxCurrency, false)
			}
		}
	case "fixed":
		// fixed(price)：按次固定价，参数恒为货币。
		for _, arg := range node.Arguments {
			w.walk(arg, ctxCurrency, false)
		}
	case "max", "min", "abs", "ceil", "floor":
		// 数学辅助：参数继承外层上下文（currency 下 max(p*2.5, 0.04) 的兜底价要缩放）。
		for _, arg := range node.Arguments {
			w.walk(arg, ctx, false)
		}
	case "resolution_ratio", "resolution", "has", "header", "param",
		"hour", "minute", "weekday", "month", "day", "holiday", "workday",
		"other", "vtps", "media_count":
		// 参数是档位名/键名/条件构造材料，或本身就是无量纲倍率
		// （resolution_ratio 的 value 是倍率而非单价，见 run.go 与
		// model/pricing_conversion.go buildPerSecondExpression 的生成口径）。
		for _, arg := range node.Arguments {
			w.walk(arg, ctxDimensionless, false)
		}
	default:
		if ctx == ctxCurrency && containsNumericLiteral(node) {
			w.err = fmt.Errorf("货币换算：未知函数 %s() 的参数单位无法判定，拒绝自动换算（请人工处理该表达式）", callee.Value)
		}
	}
}

func (w *currencyWalker) record(from, to int, value float64) {
	if from < 0 || to <= from {
		w.err = fmt.Errorf("货币换算：数字字面量缺少有效的源码位置（offset %d-%d）", from, to)
		return
	}
	scaled := roundToSignificant(value*w.scale, currencySigDigits)
	w.edits = append(w.edits, literalEdit{from: from, to: to, text: formatScaledNumber(scaled)})
}

func containsNumericLiteral(n ast.Node) bool {
	return ast.Find(n, func(node ast.Node) bool {
		switch node.(type) {
		case *ast.IntegerNode, *ast.FloatNode:
			return true
		}
		return false
	}) != nil
}

// applyLiteralEdits 按源码偏移从右到左替换数字字面量，其余内容原样保留。
// 注意：expr 的 lexer 记录的是 **rune 偏移**（档位名可能含中文），
// 必须按 rune 拼接，按字节切会撕碎多字节字符。
func applyLiteralEdits(body string, edits []literalEdit) (string, error) {
	if len(edits) == 0 {
		return body, nil
	}
	sorted := make([]literalEdit, len(edits))
	copy(sorted, edits)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].from > sorted[j].from })
	runes := []rune(body)
	for i, e := range sorted {
		if e.from < 0 || e.to > len(runes) || e.from >= e.to {
			return "", fmt.Errorf("货币换算：字面量偏移越界（%d-%d, len=%d）", e.from, e.to, len(runes))
		}
		if i+1 < len(sorted) && sorted[i+1].to > e.from {
			return "", fmt.Errorf("货币换算：字面量偏移重叠（%d-%d 与 %d-%d）",
				sorted[i+1].from, sorted[i+1].to, e.from, e.to)
		}
		runes = append(runes[:e.from], append([]rune(e.text), runes[e.to:]...)...)
	}
	return string(runes), nil
}

func roundToSignificant(v float64, digits int) float64 {
	if v == 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return v
	}
	parsed, err := strconv.ParseFloat(strconv.FormatFloat(v, 'g', digits, 64), 64)
	if err != nil {
		return v
	}
	return parsed
}

// formatScaledNumber 输出不带指数记号的十进制文本（极端量级退回 %g），
// 保证结果仍是合法的 expr 数字字面量且尽量贴近人工书写习惯。
func formatScaledNumber(v float64) string {
	if v == 0 {
		return "0"
	}
	av := math.Abs(v)
	if av >= 1e15 || av < 1e-9 {
		return strconv.FormatFloat(v, 'g', -1, 64)
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// ---------------------------------------------------------------------------
// 自检：换算后表达式输出必须恒等于原输出 × scale
// ---------------------------------------------------------------------------

// currencyCheckVector 是自检用的求值样本（token 向量 + 请求上下文）。
type currencyCheckVector struct {
	params  TokenParams
	request RequestInput
}

// currencyCheckVectors 覆盖文本/缓存/音频门控/图片张数/视频任务/请求规则等
// 表达式形态；时间函数由两个固定时刻覆盖峰谷两侧。
func currencyCheckVectors() []currencyCheckVector {
	textHeavy := TokenParams{
		P: 1_000_000, C: 200_000, Len: 1_200_000,
		CR: 50_000, CC: 10_000, CC1h: 2_000,
		Img: 5_000, ImgO: 1_000, AI: 80_000, AO: 40_000,
		ImageCount: 1,
		Other:      map[string]float64{"size": 2, "n": 3, "duration": 10},
	}
	textLight := TokenParams{P: 1_000, C: 500, Len: 1_500, ImageCount: 1}
	textTierCross := TokenParams{P: 300_000, C: 20_000, Len: 320_000, CR: 5_000, ImageCount: 1}
	audioGate := TokenParams{P: 500_000, C: 300_000, Len: 500_000, AI: 10_000, AO: 0, ImageCount: 1}
	imageBatch := TokenParams{P: 0, C: 0, ImageCount: 4, Other: map[string]float64{"size": 1.5, "n": 4}}
	video720 := TokenParams{
		P: 0, C: 0, ImageCount: 2,
		Other: map[string]float64{"seconds": 5},
	}
	video720Req := RequestInput{
		Headers: map[string]string{"anthropic-beta": "fast-mode, x"},
		Body:    []byte(`{"stream":true,"video":{"duration":8}}`),
		Video: &VideoInput{
			Seconds: 5, Resolution: "720p",
			HasVideoInput: true, HasImageInput: true, HasAudioInput: true, HasAudioOutput: true,
			ImageCount:                2,
			InputImageCount:           2,
			InputImageType:            "qima_input_1k",
			OutputImageCount:          1,
			OutputImageType:           "qima_output_2k",
			OutputWidth:               1024,
			OutputHeight:              1024,
			VideoTokensPerSecond:      1000,
			ConfiguredResolutionTiers: []string{"480p", "720p", "1080p"},
		},
	}
	video1080 := TokenParams{P: 0, C: 0}
	video1080Req := RequestInput{
		Video: &VideoInput{
			Seconds: 10, Resolution: "1080p",
			VideoTokensPerSecondByResolution: map[string]float64{"480p": 500, "720p": 1000, "1080p": 2000},
			ConfiguredResolutionTiers:        []string{"480p", "720p", "1080p"},
		},
	}
	empty := TokenParams{}
	return []currencyCheckVector{
		{params: textHeavy},
		{params: textLight},
		{params: textTierCross},
		{params: audioGate},
		{params: imageBatch},
		{params: video720, request: video720Req},
		{params: video1080, request: video1080Req},
		{params: textHeavy, request: RequestInput{Headers: map[string]string{"anthropic-beta": "fast-mode"}, Body: []byte(`{"a":1}`)}},
		{params: empty},
	}
}

// currencyCheckTimes 是两个固定时刻：北京时区的工作日上午（峰）与周末凌晨（谷），
// 让 hour()/workday() 条件在两侧都被求值。
func currencyCheckTimes() []time.Time {
	return []time.Time{
		time.Date(2026, 1, 6, 2, 30, 0, 0, time.UTC),  // 北京周二 10:30
		time.Date(2026, 1, 10, 17, 0, 0, 0, time.UTC), // 北京周六 01:00
	}
}

// assertCurrencyConversionEquivalent 用样本向量核对：换算后表达式的原始输出
// 必须等于原表达式输出 × scale（相对误差 ≤1e-6）。任何多缩/漏缩/单位误判
// 都会在这里被拒——宁可拒绝换算回退人工，也不产出可疑价格。
func assertCurrencyConversionEquivalent(original, converted string, scale float64) error {
	checked := 0
	for _, at := range currencyCheckTimes() {
		for _, vec := range currencyCheckVectors() {
			origOut, _, errOrig := RunExprWithRequestAt(original, vec.params, vec.request, at)
			if errOrig != nil {
				continue // 原表达式本身在该向量下不可求值，跳过（编译级错误已由 parser 拦截）
			}
			convOut, _, errConv := RunExprWithRequestAt(converted, vec.params, vec.request, at)
			if errConv != nil {
				return fmt.Errorf("货币换算：换算后表达式求值失败: %w", errConv)
			}
			if !isFinite(origOut) || !isFinite(convOut) {
				continue
			}
			expect := origOut * scale
			tol := math.Max(math.Abs(expect), math.Abs(convOut))*1e-6 + 1e-9
			if math.Abs(convOut-expect) > tol {
				return fmt.Errorf(
					"货币换算自检未通过：样本输出应为 %v ×%.9g = %v，实际 %v（表达式形态超出自动换算能力，请人工处理）",
					origOut, scale, expect, convOut,
				)
			}
			checked++
		}
	}
	if checked == 0 {
		return fmt.Errorf("货币换算：表达式在所有自检样本下均不可求值，拒绝自动换算")
	}
	return nil
}

func isFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}
