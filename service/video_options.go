package service

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"easytv-api/model"
)

// VideoOptions 是列表、详情、估价和提交共用的有效档位。不修改数据库或网关缓存。
type VideoOptions struct {
	Resolutions       []string
	Durations         []int
	DefaultResolution string
	SmartSeconds      int
	Conflict          bool
}

// 自动导入的完整倍率表包含基准档。手填或旧的稀疏表允许省略 ×1。
func PricedResolutions(p *model.ModelPrice) []string {
	f := p.ParsePriceFactors()
	if f == nil || f.Manual {
		return nil
	}
	var keys []string
	base := false
	for k, v := range f.Resolution {
		if v > 0 {
			keys = append(keys, k)
			base = base || math.Abs(v-1) < 1e-6
		}
	}
	if !base {
		return nil
	}
	SortVideoResolutions(keys)
	return keys
}

// SortVideoResolutions 按清晰度排列已归一的档位，避免按字符串把 1080P 放在 480P 前。
func SortVideoResolutions(keys []string) {
	height := func(key string) int {
		n, _ := strconv.Atoi(strings.TrimRight(key, "PK"))
		if strings.HasSuffix(key, "K") {
			return n * 720
		}
		return n
	}
	slices.SortFunc(keys, func(a, b string) int {
		return cmp.Or(cmp.Compare(height(a), height(b)), strings.Compare(a, b))
	})
}

func currentVideoOptions(p *model.ModelPrice) VideoOptions {
	var spec *VideoRequestSpec
	if VideoRequestSpecOf != nil {
		spec = VideoRequestSpecOf(p.Model)
	}
	return ResolveVideoOptions(p, spec)
}

// DurationOptions 让参数同步与任务校验按相同规则展开网关声明的连续时长。
func (s *VideoRequestSpec) DurationOptions() []int {
	if len(s.Durations) > 0 {
		return s.Durations
	}
	var values []int
	if s.MinDuration > 0 && s.MaxDuration >= s.MinDuration && s.MaxDuration <= 600 {
		for n := int(math.Ceil(s.MinDuration)); n <= int(s.MaxDuration); n++ {
			values = append(values, n)
		}
	}
	return values
}

func ResolveVideoOptions(p *model.ModelPrice, spec *VideoRequestSpec) VideoOptions {
	if spec == nil {
		spec = &VideoRequestSpec{}
	}
	out := VideoOptions{SmartSeconds: smartDurationSeconds(p)}
	priced := PricedResolutions(p)
	allowed := p.AllowedResolutions()
	if len(allowed) == 0 {
		allowed = priced
		if len(allowed) == 0 {
			allowed = spec.Resolutions
		}
	}
	for _, raw := range allowed {
		key := strings.ToUpper(strings.TrimSpace(raw))
		if len(priced) > 0 && !slices.Contains(priced, model.NormalizePriceResolution(key)) {
			continue
		}
		if key != "" && !slices.Contains(out.Resolutions, key) {
			out.Resolutions = append(out.Resolutions, key)
		}
	}
	if len(allowed) > 0 && len(out.Resolutions) == 0 {
		out.Conflict = true
	}
	if len(out.Resolutions) > 0 {
		out.DefaultResolution = out.Resolutions[0]
		for _, key := range []string{strings.ToUpper(spec.DefaultResolution), "720P"} {
			if slices.Contains(out.Resolutions, key) {
				out.DefaultResolution = key
				break
			}
		}
	}

	// 正数时长必须同时通过后台和网关校验。智能时长预扣仍按后台声明，缺省 15 秒。
	durations := p.AllowedDurations()
	if len(durations) == 0 {
		durations = spec.DurationOptions()
	}
	for _, n := range durations {
		if spec.durationAllowed(n) {
			out.Durations = append(out.Durations, n)
		}
	}
	if len(durations) > 0 && len(out.Durations) == 0 {
		out.Conflict = true
	}
	return out
}

func (s *VideoRequestSpec) durationAllowed(n int) bool {
	return (len(s.Durations) == 0 || slices.Contains(s.Durations, n)) &&
		float64(n) >= s.MinDuration && (s.MaxDuration <= 0 || float64(n) <= s.MaxDuration)
}

func (o VideoOptions) billResolution(name, resolution, size string) (string, error) {
	if o.Conflict {
		return "", fmt.Errorf("模型 %s 的可选档位与定价配置冲突，请联系管理员", name)
	}
	if resolution == "" {
		if size == "" {
			return o.DefaultResolution, nil
		}
		resolution = resolutionFromSize(size)
	}
	if len(o.Resolutions) > 0 && !slices.Contains(o.Resolutions, strings.ToUpper(strings.TrimSpace(resolution))) {
		return "", fmt.Errorf("%s 只支持 %s，当前请求 %s", name, strings.Join(o.Resolutions, " / "), resolution)
	}
	return resolution, nil
}
