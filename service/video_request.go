package service

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"easytv-api/model"
)

// VideoMediaRule 来自当前模型各素材槽的 input_references.media_constraints。
type VideoMediaRule struct {
	MaxCount        *int     `json:"max_count"`
	MinSeconds      float64  `json:"min_duration_seconds"`
	MaxSeconds      float64  `json:"max_duration_seconds"`
	MaxTotalSeconds float64  `json:"max_total_duration_seconds"`
	MaxBytes        int64    `json:"max_size_bytes"`
	MinSide         int      `json:"min_side_length"`
	MaxSide         int      `json:"max_side_length"`
	MaxAspectRatio  float64  `json:"max_aspect_ratio"`
	Requires        []string `json:"requires"`
	Excludes        []string `json:"excludes"`
}

type VideoRequestSpec struct {
	Media                    map[string]VideoMediaRule
	Roles                    []string
	Durations                []int
	MinDuration, MaxDuration float64
	Resolutions, Ratios      []string
	DefaultResolution        string
	CombinedLimit            float64
	NoVideo                  bool
}

// providers 在初始化时接入带缓存的模型详情。没有参数表时仍走原有定价校验。
var VideoRequestSpecOf func(string) *VideoRequestSpec

// ReadImageDimensions 只读文件头，不展开像素。未知格式由本地探测或前端补充。
func ReadImageDimensions(src io.Reader) (int, int) {
	cfg, _, err := image.DecodeConfig(io.LimitReader(src, 2<<20))
	if err != nil {
		return 0, 0
	}
	return cfg.Width, cfg.Height
}

func referencePixels(asset *model.Asset) (int, int) {
	if asset.Width > 0 && asset.Height > 0 {
		return asset.Width, asset.Height
	}
	path := localVideoPath(asset.StorageKey)
	if path == "" {
		return 0, 0
	}
	file, err := os.Open(path)
	if err != nil {
		return 0, 0
	}
	defer file.Close()
	if w, h := ReadImageDimensions(file); w > 0 && h > 0 {
		return w, h
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return probeImageSize(ctx, path)
}

// ResolveTaskInputAsset 与提供商共用任务素材权限，保留团队主体库成员个人上传的参考图。
func ResolveTaskInputAsset(task *model.GenerationTask, assetId int) (*model.Asset, error) {
	if task == nil || !queueScopeAvailable(task.UserId, task.TeamId) || assetId <= 0 {
		return nil, model.ErrNotFound
	}
	a, err := model.GetAssetByIdUnscoped(assetId)
	if err != nil || a.DeletedAt.Valid || (!inputAssetInScope(a, task.UserId, task.TeamId) && !sharedSubjectInput(task, a)) {
		return nil, fmt.Errorf("输入素材不可用：%d", assetId)
	}
	return a, nil
}

func checkVideoRequest(task *model.GenerationTask, hasPendingInputs bool, price *model.ModelPrice) error {
	if task.Type != model.TaskTypeVideo {
		return nil
	}
	var spec VideoRequestSpec
	if VideoRequestSpecOf != nil {
		if declared := VideoRequestSpecOf(task.Model); declared != nil {
			spec = *declared
		}
	}
	options := ResolveVideoOptions(price, &spec)
	spec.Resolutions = options.Resolutions
	var inputs []BatchInput
	_ = json.Unmarshal([]byte(task.Inputs), &inputs)
	var params map[string]any
	_ = json.Unmarshal([]byte(task.Params), &params)
	// 显式发出报价用的默认档，避免网关在缺省时选到另一个计费档。
	if options.DefaultResolution != "" && paramString(params, "resolution") == "" && paramString(params, "size") == "" {
		if params == nil {
			params = map[string]any{}
		}
		params["resolution"] = options.DefaultResolution
		raw, err := json.Marshal(params)
		if err != nil {
			return err
		}
		task.Params = string(raw)
	}
	return spec.check(task.Model, params, inputs, hasPendingInputs, func(id int) (*model.Asset, error) {
		return ResolveTaskInputAsset(task, id)
	})
}

func (s *VideoRequestSpec) check(name string, params map[string]any, inputs []BatchInput, hasPendingInputs bool, assetOf func(int) (*model.Asset, error)) error {
	seconds := paramInt(params, "duration", 0)
	if seconds > 0 && !s.durationAllowed(seconds) {
		return fmt.Errorf("模型 %s 不支持输出 %d 秒，请调整生成时长", name, seconds)
	}
	ratio := paramString(params, "aspect_ratio")
	if ratio == "" {
		ratio = paramString(params, "ratio")
	}
	for _, field := range []struct {
		key, value string
		allowed    []string
	}{
		{"画幅", ratio, s.Ratios}, {"分辨率", paramString(params, "resolution"), s.Resolutions},
	} {
		if field.value != "" && len(field.allowed) > 0 && !slices.ContainsFunc(field.allowed, func(v string) bool { return strings.EqualFold(v, field.value) }) {
			return fmt.Errorf("模型 %s 不支持%s %s，可用值：%s", name, field.key, field.value, strings.Join(field.allowed, " / "))
		}
	}
	counts := map[string]int{}
	for _, input := range inputs {
		counts[gatewayMediaRole(input.Role)]++
	}
	totals := map[string]float64{}
	for _, input := range inputs {
		role := gatewayMediaRole(input.Role)
		if role == "mask" {
			continue
		}
		if (s.NoVideo && role == "reference_video") || (len(s.Roles) > 0 && !slices.Contains(s.Roles, role)) {
			return fmt.Errorf("模型 %s 不支持素材 %s", name, role)
		}
		rule := s.Media[role]
		if rule.MaxCount != nil && counts[role] > *rule.MaxCount {
			return fmt.Errorf("模型 %s 的 %s 最多 %d 个", name, role, *rule.MaxCount)
		}
		for _, other := range rule.Excludes {
			if counts[other] > 0 {
				return fmt.Errorf("模型 %s 的 %s 不能与 %s 同时使用", name, role, other)
			}
		}
		for _, other := range rule.Requires {
			if !hasPendingInputs && counts[other] == 0 {
				return fmt.Errorf("模型 %s 的 %s 需要 %s", name, role, other)
			}
		}
		imageLabel := map[string]string{"reference_image": "参考图", "first_frame": "首帧", "last_frame": "尾帧"}[role]
		if imageLabel == "" && role != "reference_video" && role != "reference_audio" {
			continue
		}
		checkPixels := imageLabel != "" && (rule.MinSide > 0 || rule.MaxSide > 0 || rule.MaxAspectRatio > 0)
		checkDuration := rule.MinSeconds > 0 || rule.MaxSeconds > 0 || rule.MaxTotalSeconds > 0 || (role == "reference_video" && s.CombinedLimit > 0)
		if !checkPixels && !checkDuration && rule.MaxBytes <= 0 {
			continue
		}
		asset, err := assetOf(input.AssetId)
		if err != nil {
			return err
		}
		label := "参考视频"
		if imageLabel != "" {
			if role != "reference_image" && AssetFrameKind(asset) == model.AssetTypeVideo {
				continue // 批量编排未抽帧，不能把视频文件当图片校验。
			}
			label = imageLabel
		} else if role == "reference_audio" {
			label = "参考音频"
		}
		if rule.MaxBytes > 0 && asset.Size > rule.MaxBytes {
			return fmt.Errorf("模型 %s 的%s不能超过 %g MB", name, label, float64(rule.MaxBytes)/(1<<20))
		}
		if checkPixels {
			w, h := referencePixels(asset)
			short, long := min(w, h), max(w, h)
			if short > 0 {
				switch {
				case short < rule.MinSide:
					return fmt.Errorf("模型 %s 的%s短边至少 %d 像素，当前 %d × %d", name, label, rule.MinSide, w, h)
				case rule.MaxSide > 0 && long > rule.MaxSide:
					return fmt.Errorf("模型 %s 的%s长边最多 %d 像素，当前 %d × %d", name, label, rule.MaxSide, w, h)
				case rule.MaxAspectRatio > 0 && float64(long) > rule.MaxAspectRatio*float64(short):
					return fmt.Errorf("模型 %s 的%s长短边之比不能超过 %g，当前 %d × %d", name, label, rule.MaxAspectRatio, w, h)
				}
			}
		}
		if !checkDuration || imageLabel != "" {
			continue
		}
		d := measuredMediaSeconds(asset)
		if d <= 0 {
			return fmt.Errorf("无法读取%s时长，请重新上传", label)
		}
		if d < rule.MinSeconds {
			return fmt.Errorf("模型 %s 的%s至少 %g 秒，当前 %g 秒", name, label, rule.MinSeconds, d)
		}
		if rule.MaxSeconds > 0 && d > rule.MaxSeconds {
			return fmt.Errorf("模型 %s 的单条%s最多 %g 秒，当前 %g 秒，请裁剪后重试", name, label, rule.MaxSeconds, d)
		}
		totals[role] += d
		if role == "reference_video" && s.CombinedLimit > 0 && seconds > 0 && totals[role]+float64(seconds) > s.CombinedLimit+1e-6 {
			return fmt.Errorf("模型 %s 的参考视频和输出视频合计不能超过 %g 秒", name, s.CombinedLimit)
		}
		if rule.MaxTotalSeconds > 0 && totals[role] > rule.MaxTotalSeconds+1e-6 {
			return fmt.Errorf("模型 %s 的%s合计不能超过 %g 秒，请缩短或减少素材", name, label, rule.MaxTotalSeconds)
		}
	}
	return nil
}
