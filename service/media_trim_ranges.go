package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"

	"easytv-api/model"
)

type mediaCutRange struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
}

// 允许相邻镜头为达到模型最短参考时长而重叠。返回顺序永远与请求一致。
func parseTrimRanges(params map[string]any, duration float64) ([]mediaCutRange, error) {
	raw, err := json.Marshal(params["ranges"])
	var ranges []mediaCutRange
	if err != nil || json.Unmarshal(raw, &ranges) != nil || len(ranges) == 0 || len(ranges) > 32 {
		return nil, errors.New("请提供 1~32 个参考片段")
	}
	total := 0.0
	for i, r := range ranges {
		span := r.End - r.Start
		if r.Start < 0 || span < 0.3-1e-6 || span > 60+1e-6 || (duration > 0 && r.End > duration+0.1) {
			return nil, fmt.Errorf("参考片段 %d 的时间区间无效", i+1)
		}
		total += span
	}
	if total > 600+1e-6 {
		return nil, errors.New("参考片段总时长超过 600 秒")
	}
	return ranges, nil
}

func mediaTrimRanges(ctx context.Context, dir string, src *model.Asset, path string, params map[string]any, progress func(int, int)) ([]mediaProduct, error) {
	duration, _, _, _ := ProbeMediaInfo(ctx, path)
	if duration <= 0 {
		return nil, errors.New("无法读取原片时长")
	}
	ranges, err := parseTrimRanges(params, duration)
	if err != nil {
		return nil, err
	}
	products := make([]mediaProduct, 0, len(ranges))
	for i, r := range ranges {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out := filepath.Join(dir, fmt.Sprintf("reference-%02d.mp4", i+1))
		clips, err := mediaTrimTo(ctx, out, src, path, map[string]any{"start": r.Start, "end": r.End, "accurate": true})
		if err != nil {
			return nil, fmt.Errorf("参考片段 %d: %w", i+1, err)
		}
		clip := clips[0]
		if clip.Duration <= 0 || clip.Width <= 0 || clip.Height <= 0 || math.Abs(clip.Duration-(r.End-r.Start)) > 0.25 {
			return nil, fmt.Errorf("参考片段 %d 校验失败", i+1)
		}
		clip.Label = fmt.Sprintf("参考片段 %d", i+1)
		clip.Name = clip.Label + " · " + mediaBaseName(src.Name) + ".mp4"
		products = append(products, clip)
		progress(i+1, len(ranges))
	}
	return products, nil
}
