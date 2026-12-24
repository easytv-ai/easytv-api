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
	Manual                     bool               `json:"manual,omitempty"` // 手动分档不随网关自动刷新
	Resolution                 map[string]float64 `json:"resolution,omitempty"`
	VideoInput                 map[string]float64 `json:"video_input,omitempty"`
	VideoInputRatio            float64            `json:"video_input_ratio,omitempty"`
	VideoInputAddSeconds       float64            `json:"video_input_add_seconds,omitempty"`
	VideoInputBillSeconds      bool               `json:"video_input_bill_seconds,omitempty"`
	ReferenceImageRatio        float64            `json:"reference_image_ratio,omitempty"`
	ReferenceImageAddSeconds   float64            `json:"reference_image_add_seconds,omitempty"`
	ReferenceImageWithoutVideo bool               `json:"reference_image_without_video,omitempty"`
	AudioOutputRatio           float64            `json:"audio_output_ratio,omitempty"`
	ImageInputRatio            float64            `json:"image_input_ratio,omitempty"`
	ImageQuality               map[string]float64 `json:"image_quality,omitempty"`
	ImageOutputTier            map[string]float64 `json:"image_output_tier,omitempty"`
}

func ValidPriceFactors(raw string) bool {
	if len(raw) > 8192 || !strings.HasPrefix(raw, "{") || !json.Valid([]byte(raw)) {
		return false
	}
	var f PriceFactorTable
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&f) != nil {
		return false
	}
	for _, v := range []float64{f.ImageInputRatio, f.VideoInputRatio, f.VideoInputAddSeconds, f.ReferenceImageRatio, f.ReferenceImageAddSeconds, f.AudioOutputRatio} {
		if v < 0 || v > 1000 {
			return false
		}
	}
	for name, tiers := range map[string]map[string]float64{"quality": f.ImageQuality, "size": f.ImageOutputTier, "resolution": f.Resolution, "input": f.VideoInput} {
		for k, v := range tiers {
			if k == "" || v <= 0 || v > 1000 {
				return false
			}
			switch name {
			case "quality":
				if ImageQualityForTask(k, "") != k {
					return false
				}
			case "size":
				if NormalizePriceImageTier(k, 0, 0) != k {
					return false
				}
			default:
				if NormalizePriceResolution(k) != k {
					return false
				}
			}
		}
	}
	return true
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
	if !table.Manual && len(table.Resolution) == 0 && len(table.VideoInput) == 0 && table.VideoInputRatio <= 0 && table.VideoInputAddSeconds <= 0 && !table.VideoInputBillSeconds && table.ReferenceImageRatio <= 0 && table.ReferenceImageAddSeconds <= 0 && table.AudioOutputRatio <= 0 && table.ImageInputRatio <= 0 && len(table.ImageOutputTier) == 0 && len(table.ImageQuality) == 0 {
		return nil
	}
	return &table
}

func HasManualFactors(raw string) bool {
	var table PriceFactorTable
	return json.Unmarshal([]byte(raw), &table) == nil && table.Manual
}

// ChargeFactor 当前分辨率、时长、是否带参考视频时，相对基准单价的倍率。没有表或对不上档位时为 1。
// seconds 用本次输出秒数；不足 1 秒且表达式含 1+N/秒 时按 5 秒，和按秒计费的缺省时长一致。
// inputSeconds 是参考视频的秒数。video_input_bill_seconds 时计费秒数 = 输出 + 参考，单价仍按输出分辨率。
func (p *ModelPrice) ChargeFactor(resolution string, seconds int, hasVideoInput bool, inputSeconds int) float64 {
	return p.ChargeFactorForTask(resolution, seconds, hasVideoInput, inputSeconds, 0, false)
}

// ChargeFactorForTask 视频任务的完整倍率：分辨率、参考视频、参考图与输出音频。
func (p *ModelPrice) ChargeFactorForTask(resolution string, seconds int, hasVideoInput bool, inputSeconds, images int, hasAudioOutput bool) float64 {
	table := p.ParsePriceFactors()
	if table == nil && !hasVideoInput && images == 0 && !hasAudioOutput {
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
	if images > 0 && table != nil && !(hasVideoInput && table.ReferenceImageWithoutVideo) {
		mult *= referenceImageFactor(table, seconds)
		// 固定的按张附加费与视频分辨率、输出时长无关。
		if seconds > 0 && table.ImageInputRatio > 0 {
			mult += table.ImageInputRatio * float64(images) / float64(seconds)
		}
	}
	if hasAudioOutput && table != nil && table.AudioOutputRatio > 0 {
		mult *= table.AudioOutputRatio
	}
	if mult <= 0 {
		return 1
	}
	return mult
}

// ImageQualityForTask 在提交网关与计费时共用同一档位。
func ImageQualityForTask(quality, clarity string) string {
	switch strings.ToLower(strings.TrimSpace(quality)) {
	case "low":
		return "low"
	case "high", "hd":
		return "high"
	case "xhigh", "max":
		return strings.ToLower(strings.TrimSpace(quality))
	case "":
		if strings.EqualFold(strings.TrimSpace(clarity), "2K") {
			return "high"
		}
	}
	return "medium"
}

func (p *ModelPrice) ImageChargeFactor(outputTier string, inputCount int) float64 {
	return p.ImageChargeFactorForTask(outputTier, "medium", inputCount)
}

// 输出档与画质相乘，输入图片另计，不受输出画质影响。
func (p *ModelPrice) ImageChargeFactorForTask(outputTier, quality string, inputCount int) float64 {
	table := p.ParsePriceFactors()
	if table == nil {
		return 1
	}
	tier := NormalizePriceImageTier(outputTier, 0, 0)
	factor := table.ImageOutputTier[tier]
	if factor <= 0 && tier == "4K" {
		factor = table.ImageOutputTier["2K"]
	}
	if factor <= 0 {
		factor = 1
	}
	if q := table.ImageQuality[quality]; q > 0 {
		factor *= q
	}
	if inputCount > 0 && table.ImageInputRatio > 0 {
		factor += table.ImageInputRatio * float64(inputCount)
	}
	if factor <= 0 {
		return 1
	}
	return factor
}

func referenceImageFactor(table *PriceFactorTable, seconds int) float64 {
	ratio := table.ReferenceImageRatio
	if ratio <= 0 {
		ratio = 1
	}
	if table.ReferenceImageAddSeconds > 0 {
		sec := seconds
		if sec < 1 {
			sec = 5
		}
		return (1 + table.ReferenceImageAddSeconds/float64(sec)) * ratio
	}
	return ratio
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

// NormalizePriceImageTier 识别明确的尺寸档或实际像素宽高。
func NormalizePriceImageTier(size string, width, height int) string {
	v := strings.ToLower(strings.TrimSpace(size))
	v = strings.ReplaceAll(v, "*", "x")
	v = strings.ReplaceAll(v, "×", "x")
	if v == "0.5k" || v == "512" {
		return "0.5K"
	}
	if strings.Contains(v, "4k") {
		return "4K"
	}
	if strings.Contains(v, "2k") {
		return "2K"
	}
	if w, h, ok := parseImageSize(v); ok {
		width, height = w, h
	}
	if width == 512 && height == 512 {
		return "0.5K"
	}
	if width >= 3840 || height >= 3840 || int64(width)*int64(height) >= 8_000_000 {
		return "4K"
	}
	if width > 0 && height > 0 && int64(width)*int64(height) >= 4_000_000 {
		return "2K"
	}
	// 2560x1440 这类宽屏 2K 不到 400 万像素，按长边算
	if width >= 2048 || height >= 2048 {
		return "2K"
	}
	return "1K"
}

func parseImageSize(v string) (int, int, bool) {
	if !strings.Contains(v, "x") {
		return 0, 0, false
	}
	parts := strings.SplitN(v, "x", 2)
	w, errW := strconv.Atoi(strings.TrimSpace(parts[0]))
	h, errH := strconv.Atoi(strings.TrimSpace(parts[1]))
	if errW != nil || errH != nil || w <= 0 || h <= 0 {
		return 0, 0, false
	}
	return w, h, true
}
