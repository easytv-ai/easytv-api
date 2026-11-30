package model

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

// PriceFactorTable 相对基准档的计价倍率。
// points_per_unit 是基准档（720P，没有则最低档）的单价；resolution 的值是「该档 / 基准档」。
// video_input 是带参考视频时再乘的倍率（按分辨率）；没有该档时用 video_input_ratio。
// video_input_add_seconds > 0 时，参考视频倍率是 (1 + 该值/秒数) × video_input[分辨率]，对应网关表达式 1 + N/seconds。
// video_input_bill_seconds 为真时，参考视频不另乘倍率：计费秒数 = 输出秒数 + 参考视频秒数，单价仍按输出分辨率。万相 3.0 走这条。
type PriceFactorTable struct {
	Resolution            map[string]float64 `json:"resolution,omitempty"`
	VideoInput            map[string]float64 `json:"video_input,omitempty"`
	VideoInputRatio       float64            `json:"video_input_ratio,omitempty"`
	VideoInputAddSeconds  float64            `json:"video_input_add_seconds,omitempty"`
	VideoInputBillSeconds bool               `json:"video_input_bill_seconds,omitempty"`
}

// ParsePriceFactors 解析定价上的倍率表；没有有效倍率时返回 nil。
func (p *ModelPrice) ParsePriceFactors() *PriceFactorTable {
	if p == nil {
		return nil
	}
	raw := strings.TrimSpace(p.PriceFactors)
	if raw == "" || raw == "{}" || raw == "null" {
		return nil
	}
	var table PriceFactorTable
	if json.Unmarshal([]byte(raw), &table) != nil {
		return nil
	}
	if len(table.Resolution) == 0 && len(table.VideoInput) == 0 && table.VideoInputRatio <= 0 && table.VideoInputAddSeconds <= 0 && !table.VideoInputBillSeconds {
		return nil
	}
	return &table
}

// ChargeFactor 当前分辨率、时长、是否带参考视频时，相对基准单价的倍率。没有表或对不上档位时为 1。
// seconds 用本次输出秒数；不足 1 秒且表达式含 1+N/秒 时按 5 秒，和按秒计费的缺省时长一致。
// inputSeconds 是参考视频的秒数。video_input_bill_seconds 时计费秒数 = 输出 + 参考，单价仍按输出分辨率。
func (p *ModelPrice) ChargeFactor(resolution string, seconds int, hasVideoInput bool, inputSeconds int) float64 {
	table := p.ParsePriceFactors()
	if table == nil && !hasVideoInput {
		return 1
	}
	mult := 1.0
	key := ""
	if table != nil {
		key = NormalizePriceResolution(resolution)
		if key != "" {
			if ratio, ok := table.Resolution[key]; ok && ratio > 0 {
				mult = ratio
			}
		}
	}
	if hasVideoInput {
		if billsReferenceSeconds(p, table) {
			mult *= referenceSecondsFactor(seconds, inputSeconds)
		} else if table != nil {
			mult *= videoInputFactor(table, key, seconds)
		}
	}
	if mult <= 0 {
		return 1
	}
	return mult
}

// NeedsReferenceSeconds 这次计价要不要把参考视频的秒数加进计费时长。
func (p *ModelPrice) NeedsReferenceSeconds() bool {
	return billsReferenceSeconds(p, p.ParsePriceFactors())
}

// billsReferenceSeconds 参考视频按自身秒数并进计费时长，不再乘另一档倍率。
// 万相 3.0 的网关表达式只写了输出秒数，官方规则是输入视频和输出视频都按输出分辨率的单价计秒。
func billsReferenceSeconds(p *ModelPrice, table *PriceFactorTable) bool {
	if table != nil && table.VideoInputBillSeconds {
		return true
	}
	if table != nil && (len(table.VideoInput) > 0 || table.VideoInputRatio > 0 || table.VideoInputAddSeconds > 0) {
		return false
	}
	if p == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(p.Model)) {
	case "wan3.0-video", "wan3.0-video-prime":
		return true
	default:
		return false
	}
}

func referenceSecondsFactor(outputSeconds, inputSeconds int) float64 {
	out := outputSeconds
	if out < 1 {
		out = 5
	}
	extra := inputSeconds
	if extra < 0 {
		extra = 0
	}
	if extra == 0 {
		return 1
	}
	return float64(out+extra) / float64(out)
}

func videoInputFactor(table *PriceFactorTable, key string, seconds int) float64 {
	ratio := 0.0
	if key != "" {
		if value, ok := table.VideoInput[key]; ok && value > 0 {
			ratio = value
		}
	}
	if ratio <= 0 && table.VideoInputRatio > 0 {
		ratio = table.VideoInputRatio
	}
	if ratio <= 0 && key == "" {
		for res, value := range table.Resolution {
			if math.Abs(value-1) < 1e-6 {
				if input, ok := table.VideoInput[res]; ok && input > 0 {
					ratio = input
					break
				}
			}
		}
	}
	if table.VideoInputAddSeconds > 0 {
		if ratio <= 0 {
			ratio = 1
		}
		sec := seconds
		if sec < 1 {
			sec = 5
		}
		return (1 + table.VideoInputAddSeconds/float64(sec)) * ratio
	}
	if ratio <= 0 {
		return 1
	}
	return ratio
}

// ScalePoints 把整数积分乘上倍率。倍率接近 1 时原样返回；乘完贴近整数就取整数，否则向上取整，至少 1。
func ScalePoints(points int, factor float64) int {
	if points <= 0 || factor <= 0 || math.Abs(factor-1) < 1e-9 {
		return points
	}
	scaled := float64(points) * factor
	nearest := math.Round(scaled)
	if math.Abs(scaled-nearest) < 1e-6 {
		if nearest < 1 {
			return 1
		}
		return int(nearest)
	}
	out := int(math.Ceil(scaled - 1e-9))
	if out < 1 {
		return 1
	}
	return out
}

// NormalizePriceResolution 把 720 / 720p / 1080P / 2k 收成 720P / 2K。认不出返回空。
func NormalizePriceResolution(key string) string {
	v := strings.ToUpper(strings.TrimSpace(key))
	if v == "" {
		return ""
	}
	if strings.HasSuffix(v, "K") {
		if _, err := strconv.Atoi(strings.TrimSuffix(v, "K")); err == nil {
			return v
		}
		return ""
	}
	digits := strings.TrimSuffix(v, "P")
	n, err := strconv.Atoi(digits)
	if err != nil || n <= 0 {
		return ""
	}
	return digits + "P"
}
