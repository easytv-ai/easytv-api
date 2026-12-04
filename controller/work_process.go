package controller

import (
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
)

// processGraphNode 画布存档里公开制作过程要用的字段。
// 组内节点的 position 相对父组，不能直接当画布坐标。
type processGraphNode struct {
	Id         string `json:"id"`
	ParentNode string `json:"parentNode"`
	Position   struct {
		X float64 `json:"x"`
		Y float64 `json:"y"`
	} `json:"position"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
	Style  struct {
		Width  any `json:"width"`
		Height any `json:"height"`
	} `json:"style"`
	Data struct {
		Kind    string `json:"kind"`
		Label   string `json:"label"`
		Prompt  string `json:"prompt"`
		Content string `json:"content"`
		Model   string `json:"model"`
		RefUrl  string `json:"refUrl"`
		AssetId int    `json:"assetId"`
		Params  struct {
			Ratio string `json:"ratio"`
			Size  string `json:"size"`
		} `json:"params"`
		CropRect struct {
			Width  float64 `json:"width"`
			Height float64 `json:"height"`
		} `json:"cropRect"`
	} `json:"data"`
}

func parseProcessDim(value any) float64 {
	switch n := value.(type) {
	case float64:
		if n > 0 {
			return n
		}
	case string:
		s := strings.TrimSpace(n)
		s = strings.TrimSuffix(strings.TrimSuffix(s, "px"), "PX")
		f, err := strconv.ParseFloat(s, 64)
		if err == nil && f > 0 {
			return f
		}
	}
	return 0
}

func processNodeSize(n processGraphNode) (float64, float64) {
	w, h := n.Width, n.Height
	if w <= 0 {
		w = parseProcessDim(n.Style.Width)
	}
	if h <= 0 {
		h = parseProcessDim(n.Style.Height)
	}
	return w, h
}

// absProcessPoint 沿 parentNode 把相对坐标加成画布绝对坐标。
func absProcessPoint(n processGraphNode, byID map[string]processGraphNode) (float64, float64) {
	x, y := n.Position.X, n.Position.Y
	seen := map[string]bool{}
	pid := n.ParentNode
	for pid != "" && !seen[pid] {
		seen[pid] = true
		parent, ok := byID[pid]
		if !ok {
			break
		}
		x += parent.Position.X
		y += parent.Position.Y
		pid = parent.ParentNode
	}
	return x, y
}

// buildWorkProcessNodes 公开制作过程节点：组框在前，内容节点用绝对坐标，避免打组后叠在一起。
func buildWorkProcessNodes(list []processGraphNode) []gin.H {
	byID := make(map[string]processGraphNode, len(list))
	for _, n := range list {
		if n.Id != "" {
			byID[n.Id] = n
		}
	}
	groups := make([]gin.H, 0)
	rest := make([]gin.H, 0, len(list))
	for _, n := range list {
		if n.Data.Kind == "" {
			continue
		}
		x, y := absProcessPoint(n, byID)
		if n.Data.Kind == "group" {
			w, h := processNodeSize(n)
			if w <= 0 || h <= 0 {
				continue
			}
			groups = append(groups, gin.H{
				"id":    n.Id,
				"kind":  "group",
				"label": n.Data.Label,
				"x":     x,
				"y":     y,
				"w":     w,
				"h":     h,
			})
			continue
		}
		// 只暴露资产地址（生成产物 / 上传素材），文本节点内容直接给
		content := ""
		if n.Data.Kind == "text" || n.Data.AssetId > 0 {
			content = n.Data.Content
		}
		item := gin.H{
			"id":      n.Id,
			"kind":    n.Data.Kind,
			"label":   n.Data.Label,
			"prompt":  n.Data.Prompt,
			"content": content,
			"model":   n.Data.Model,
			"ref_url": n.Data.RefUrl,
			"x":       x,
			"y":       y,
		}
		// 卡片宽高跟编辑器走：9:16 是竖卡。不带的话公开页会落成空节点的 16:9，同一套坐标就错位。
		if w, h := processNodeSize(n); w > 0 && h > 0 {
			item["w"] = w
			item["h"] = h
		}
		if ratio := strings.TrimSpace(n.Data.Params.Ratio); ratio != "" {
			item["ratio"] = ratio
		}
		if size := strings.TrimSpace(n.Data.Params.Size); size != "" {
			item["size"] = size
		}
		if n.Data.CropRect.Width > 0 && n.Data.CropRect.Height > 0 {
			item["crop_w"] = n.Data.CropRect.Width
			item["crop_h"] = n.Data.CropRect.Height
		}
		rest = append(rest, item)
	}
	return append(groups, rest...)
}
