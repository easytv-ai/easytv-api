package service

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"

	"easytv-api/common"
	"easytv-api/model"
)

type viralAnalysisSpec struct {
	Model  string    `json:"model"`
	Prompt string    `json:"prompt"`
	Times  []float64 `json:"times"`
	Budget *int      `json:"budget_points"`
}

func parseViralAnalysis(params map[string]any) (viralAnalysisSpec, error) {
	var spec viralAnalysisSpec
	raw, err := json.Marshal(params)
	if err != nil || json.Unmarshal(raw, &spec) != nil || spec.Budget == nil || *spec.Budget < 0 || strings.TrimSpace(spec.Prompt) == "" || len(spec.Prompt) > 32000 || spec.Model == "" || len(spec.Times) < 1 || len(spec.Times) > 16 {
		return spec, errors.New("请确认拉片模型、采样点和预算")
	}
	for i, t := range spec.Times {
		if t < 0 || t > 7200 || (i > 0 && t <= spec.Times[i-1]) {
			return spec, errors.New("拉片采样时间无效")
		}
	}
	return spec, nil
}

func runViralAnalysis(ctx context.Context, dir string, j *model.MediaJob, src *model.Asset, path string, params map[string]any) error {
	if j.Action == "viral_accents" {
		out := filepath.Join(dir, "speech.pcm")
		if _, err := runMediaFFmpeg(ctx, out, "-y", "-i", path, "-vn", "-t", "1200", "-ac", "1", "-ar", "16000", "-f", "s16le", out); err != nil {
			return err
		}
		samples, err := os.ReadFile(out)
		if err != nil || len(samples) < 2 {
			return errors.New("没有可分析的声音")
		}
		times, _ := json.Marshal(viralAccents(samples))
		j.SetOutputs([]model.MediaOutput{{Type: model.AssetTypeText, Text: string(times)}})
		return model.UpdateMediaJob(j.Id, map[string]any{"status": model.MediaStatusDone, "progress": 100, "outputs": j.Outputs, "finished_at": common.GetTimestamp()})
	}
	spec, err := parseViralAnalysis(params)
	if err != nil {
		return err
	}
	provider := FindProvider(model.TaskTypeText, spec.Model)
	if provider == nil {
		return errors.New("拉片模型不可用")
	}
	// 每张图片最多四格，按前端提示词中的时间顺序排列，模型最多接收四张。
	if src.Width <= 0 || src.Height <= 0 {
		_, src.Width, src.Height, _ = ProbeMediaInfo(ctx, path)
	}
	group := (len(spec.Times) + 3) / 4
	products := []mediaProduct{}
	for start := 0; start < len(spec.Times); start += group {
		paths := []string{}
		var single mediaProduct
		for i := start; i < start+group && i < len(spec.Times); i++ {
			if src.Duration > 0 && spec.Times[i] > src.Duration+0.1 {
				return errors.New("采样时间超出原片时长")
			}
			sub := filepath.Join(dir, fmt.Sprintf("frame-%d", i))
			if err := os.Mkdir(sub, 0700); err != nil {
				return err
			}
			at := spec.Times[i]
			frames, err := mediaExtractFrame(ctx, sub, src, path, map[string]any{"at": at})
			if err != nil && at > 0 && src.Duration > 0 && src.Duration-at < 1 {
				frames, err = mediaExtractFrame(ctx, sub, src, path, map[string]any{"at": math.Max(0, at-0.5)})
			}
			if err != nil {
				return err
			}
			single = frames[0]
			paths = append(paths, single.Path)
			setMediaProgress(j, 35+(i+1)*40/len(spec.Times))
		}
		if len(paths) > 1 {
			sub := filepath.Join(dir, fmt.Sprintf("grid-%d", start))
			if err := os.Mkdir(sub, 0700); err != nil {
				return err
			}
			w, h := src.Width, src.Height
			if w <= 0 || h <= 0 || w > h*5 || h > w*5 {
				return errors.New("原片尺寸无效")
			}
			cell := 768
			if w < h {
				cell = 768 * w / h
			}
			grid, err := mediaMontageFiles(ctx, sub, src, paths, montageSpec{Cols: 2, Gap: 4, Number: true, Ratio: "original", Bg: "white", Cell: cell}, w, h)
			if err != nil {
				return err
			}
			single = grid[0]
		}
		products = append(products, single)
	}
	_, frames, err := uploadMediaProducts(j, src, products)
	if err != nil {
		discardMediaAssets(frames)
		return err
	}
	inputs := make([]BatchInput, len(frames))
	for i, f := range frames {
		inputs[i] = BatchInput{AssetId: f.Id, Role: "image"}
	}
	raw, _ := json.Marshal(inputs)
	task := &model.GenerationTask{UserId: j.UserId, TeamId: j.TeamId, ProjectId: j.ProjectId, CanvasId: j.CanvasId, NodeId: j.NodeId,
		Type: model.TaskTypeText, Model: spec.Model, Provider: provider.Name(), Prompt: spec.Prompt, MaxCharge: spec.Budget,
		Params: fmt.Sprintf(`{"reverse":"timestamped","frames":%d}`, len(spec.Times)), Inputs: string(raw)}
	started, err := StartTask(task, provider)
	if err != nil {
		return err
	}
	// 已经有付费任务后绝不重新入队。后续状态和文本由 MergeMediaJobTasks 读取。
	return model.UpdateMediaJob(j.Id, map[string]any{"engine": model.MediaEngineModel, "task_id": started.Id, "status": model.MediaStatusQueued, "progress": 0})
}

// 16 kHz 单声道，每 50ms 对比 RMS 与移动平均，和画布本地检测使用相同阈值。
func viralAccents(samples []byte) []float64 {
	accents := []float64{}
	average, previous, last := 0.0, 0.0, -1.0
	for i := 0; i+1 < len(samples); i += 1600 {
		var energy, n float64
		for j := i; j < i+1600 && j+1 < len(samples); j += 2 {
			x := float64(int16(binary.LittleEndian.Uint16(samples[j:]))) / 32768
			energy += x * x
			n++
		}
		level, sec := math.Sqrt(energy/n), float64(i)/32000
		if level > math.Max(0.04, math.Max(2*average, 1.45*previous)) && sec-last >= 0.32 {
			accents = append(accents, sec)
			last = sec
		}
		average, previous = average*0.8+level*0.2, level
	}
	return accents
}
