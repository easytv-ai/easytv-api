package billingexpr

import (
	"fmt"
	"math"
	"strings"
	"sync"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/vm"
)

const maxCacheSize = 256

// DefaultExprVersion is used when an expression string has no version prefix.
const DefaultExprVersion = 1

// ExprVersionCNY 表示表达式系数以人民币/1M 计价（v2:）。
//
// v1 的系数是 USD/1M，结算按 `expr/1e6 × QuotaPerUnit` 折成 quota；
// v2 的系数是 CNY/1M，结算同式后再除以站点汇率（USDExchangeRate），
// 保证「后台填多少人民币就扣多少人民币」，不再依赖保存时的汇率。
// 该汇率必须在预扣时冻结进 BillingSnapshot，异步任务结算才不会受后续
// 汇率刷新任务影响。
const ExprVersionCNY = 2

// ParseExprVersion extracts the version tag and body from an expression string.
// Format: "v1:tier(...)" → version=1, body="tier(...)".
// No prefix defaults to DefaultExprVersion.
//
// 版本只影响系数的货币口径（见 ExprVersionCNY），不影响编译环境：
// v1/v2 共用同一套变量与函数白名单。
func ParseExprVersion(exprStr string) (version int, body string) {
	if v, rest, ok := stripVersionPrefix(exprStr, "v2:", ExprVersionCNY); ok {
		return v, rest
	}
	if v, rest, ok := stripVersionPrefix(exprStr, "v1:", 1); ok {
		return v, rest
	}
	return DefaultExprVersion, exprStr
}

// stripVersionPrefix 识别位于字符串开头（允许前置若干左括号）的版本前缀。
//
// 允许前置括号是因为「基础表达式 + 请求规则」组合后的形态是 `(v2:... ) * rules`：
// 管理端在拼接规则时会把基础表达式整体加括号，若前缀被包进括号里，
// 只认串首的实现就剥不掉，表达式会因 `v2:` 非法 token 直接编译失败。
// 正文原样保留，前缀只是从串内被摘掉。
func stripVersionPrefix(exprStr, prefix string, version int) (int, string, bool) {
	if strings.HasPrefix(exprStr, prefix) {
		return version, exprStr[len(prefix):], true
	}
	i := 0
	for i < len(exprStr) && exprStr[i] == '(' {
		i++
	}
	if i > 0 && strings.HasPrefix(exprStr[i:], prefix) {
		return version, exprStr[:i] + exprStr[i+len(prefix):], true
	}
	return 0, "", false
}

type cachedEntry struct {
	prog     *vm.Program
	usedVars map[string]bool
	version  int
}

var (
	cacheMu sync.RWMutex
	cache   = make(map[string]*cachedEntry, 64)
)

// compileEnvPrototypeV1 is the v1 type-checking prototype used at compile time.
var compileEnvPrototypeV1 = map[string]interface{}{
	"p":     float64(0),
	"c":     float64(0),
	"len":   float64(0),
	"cr":    float64(0),
	"cc":    float64(0),
	"cc1h":  float64(0),
	"cc12h": float64(0),
	"img":   float64(0),
	"img_o": float64(0),
	"ai":    float64(0),
	"ao":    float64(0),
	// 任务/图片类请求上下文（来自 RequestInput.Video；文本请求取安全默认值）
	"image_count":      float64(1),
	"seconds":          float64(0),
	"resolution":       func(string) bool { return false },
	"resolution_ratio": func(string, float64) float64 { return 0 },
	"has_video_input":  func() bool { return false },
	"has_image_input":  func() bool { return false },
	"has_audio_input":  func() bool { return false },
	"has_audio_output": func() bool { return false },
	"media_count":      func() float64 { return 1 },
	// 图片输入/输出计量（qwen-image-3.0）：张数与 1K/2K 档位
	"image_input_count":   float64(0),
	"image_output_count":  float64(0),
	"image_input_tier":    float64(0),
	"image_output_tier":   float64(0),
	"image_output_width":  float64(0),
	"image_output_height": float64(0),
	"vtps":                func() float64 { return 0 },
	"other":               func(string) float64 { return 1 },
	// fixed(amount)：按次固定价（USD/次），把表达式标记为按次计费
	"tier":    func(string, float64) float64 { return 0 },
	"fixed":   func(float64) float64 { return 0 },
	"header":  func(string) string { return "" },
	"param":   func(string) interface{} { return nil },
	"has":     func(interface{}, string) bool { return false },
	"hour":    func(string) int { return 0 },
	"minute":  func(string) int { return 0 },
	"weekday": func(string) int { return 0 },
	"month":   func(string) int { return 0 },
	"day":     func(string) int { return 0 },
	"holiday": func(string) int { return 0 },
	"workday": func(string) int { return 0 },
	"max":     math.Max,
	"min":     math.Min,
	"abs":     math.Abs,
	"ceil":    math.Ceil,
	"floor":   math.Floor,
}

func getCompileEnv(version int) map[string]interface{} {
	switch version {
	default:
		return compileEnvPrototypeV1
	}
}

// CompileFromCache compiles an expression string, using a cached program when
// available. The cache is keyed by the SHA-256 hex digest of the expression.
func CompileFromCache(exprStr string) (*vm.Program, error) {
	return compileFromCacheByHash(exprStr, ExprHashString(exprStr))
}

// CompileFromCacheByHash is like CompileFromCache but accepts a pre-computed
// hash, useful when the caller already has the BillingSnapshot.ExprHash.
func CompileFromCacheByHash(exprStr, hash string) (*vm.Program, error) {
	return compileFromCacheByHash(exprStr, hash)
}

func compileFromCacheByHash(exprStr, hash string) (*vm.Program, error) {
	cacheMu.RLock()
	if entry, ok := cache[hash]; ok {
		cacheMu.RUnlock()
		return entry.prog, nil
	}
	cacheMu.RUnlock()

	version, body := ParseExprVersion(exprStr)
	prog, err := expr.Compile(body, expr.Env(getCompileEnv(version)), expr.AsFloat64())
	if err != nil {
		return nil, fmt.Errorf("expr compile error: %w", err)
	}

	vars := extractUsedVars(prog)

	cacheMu.Lock()
	if len(cache) >= maxCacheSize {
		cache = make(map[string]*cachedEntry, 64)
	}
	cache[hash] = &cachedEntry{prog: prog, usedVars: vars, version: version}
	cacheMu.Unlock()

	return prog, nil
}

// ExprVersion returns the version of a cached expression. Returns DefaultExprVersion
// if the expression hasn't been compiled yet or is empty.
func ExprVersion(exprStr string) int {
	if exprStr == "" {
		return DefaultExprVersion
	}
	hash := ExprHashString(exprStr)
	cacheMu.RLock()
	if entry, ok := cache[hash]; ok {
		cacheMu.RUnlock()
		return entry.version
	}
	cacheMu.RUnlock()
	v, _ := ParseExprVersion(exprStr)
	return v
}

func extractUsedVars(prog *vm.Program) map[string]bool {
	vars := make(map[string]bool)
	node := prog.Node()
	ast.Find(node, func(n ast.Node) bool {
		if id, ok := n.(*ast.IdentifierNode); ok {
			vars[id.Value] = true
		}
		return false
	})
	return vars
}

// UsedVars returns the set of identifier names referenced by an expression.
// The result is cached alongside the compiled program. Returns nil for empty input.
func UsedVars(exprStr string) map[string]bool {
	if exprStr == "" {
		return nil
	}
	hash := ExprHashString(exprStr)
	cacheMu.RLock()
	if entry, ok := cache[hash]; ok {
		cacheMu.RUnlock()
		return entry.usedVars
	}
	cacheMu.RUnlock()

	// Compile (and cache) to populate usedVars
	if _, err := compileFromCacheByHash(exprStr, hash); err != nil {
		return nil
	}
	cacheMu.RLock()
	entry, ok := cache[hash]
	cacheMu.RUnlock()
	if ok {
		return entry.usedVars
	}
	return nil
}

// InvalidateCache clears the compiled-expression cache.
// Called when billing rules are updated.
func InvalidateCache() {
	cacheMu.Lock()
	cache = make(map[string]*cachedEntry, 64)
	cacheMu.Unlock()
}
