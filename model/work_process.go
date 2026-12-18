package model

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"

	"gorm.io/gorm"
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
		Kind      string `json:"kind"`
		Label     string `json:"label"`
		Prompt    string `json:"prompt"`
		Content   string `json:"content"`
		Model     string `json:"model"`
		RefUrl    string `json:"refUrl"`
		VideoMode string `json:"videoMode"`
		AssetId   int    `json:"assetId"`
		Params    struct {
			Ratio      string `json:"ratio"`
			Size       string `json:"size"`
			Mode       any    `json:"mode"`
			Resolution any    `json:"resolution"`
			Clarity    any    `json:"clarity"`
			Duration   any    `json:"duration"`
			Audio      any    `json:"audio"`
			Seed       any    `json:"seed"`
			Count      any    `json:"count"`
		} `json:"params"`
		CropRect struct {
			Width  float64 `json:"width"`
			Height float64 `json:"height"`
		} `json:"cropRect"`
	} `json:"data"`
}

// 公开预览只取可展示的生成规格。兼容历史画布中的数字字符串，不透传整个 params。
func processGenerationSpec(n processGraphNode) map[string]any {
	p := n.Data.Params
	spec := map[string]any{}
	mode, _ := p.Mode.(string)
	if mode == "" || n.Data.VideoMode == "talking" {
		mode = n.Data.VideoMode
	}
	if n.Data.Kind == "video" && mode != "" {
		spec["mode"] = mode
	}
	for _, value := range []any{p.Resolution, p.Clarity} {
		if s, ok := value.(string); ok && strings.TrimSpace(s) != "" {
			spec["resolution"] = strings.TrimSpace(s)
			break
		}
	}
	for key, value := range map[string]any{"duration": p.Duration, "seed": p.Seed, "count": p.Count} {
		if s, ok := value.(string); ok {
			num, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
			if err != nil || math.IsNaN(num) || math.IsInf(num, 0) {
				continue
			}
			value = num
		}
		if num, ok := value.(float64); ok {
			spec[key] = num
		}
	}
	if audio, ok := p.Audio.(bool); ok {
		spec["audio"] = audio
	}
	return spec
}

// 只为当前公开画布上的素材补充展示信息，不向匿名访问者返回资产 ID 或存储信息。
func processMediaInfo(asset *Asset, finalID int) map[string]any {
	info := map[string]any{}
	if asset.Width > 0 && asset.Height > 0 {
		info["width"], info["height"] = asset.Width, asset.Height
	}
	if asset.Duration > 0 {
		info["duration"] = asset.Duration
	}
	if asset.Source == AssetSourceGenerated {
		info["generated"] = true
	}
	if asset.Type == AssetTypeVideo && asset.Id == finalID && finalID > 0 {
		info["final"] = true
	}
	return info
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
func buildWorkProcessNodes(list []processGraphNode) []map[string]any {
	byID := make(map[string]processGraphNode, len(list))
	for _, n := range list {
		if n.Id != "" {
			byID[n.Id] = n
		}
	}
	groups := make([]map[string]any, 0)
	rest := make([]map[string]any, 0, len(list))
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
			groups = append(groups, map[string]any{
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
		item := map[string]any{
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
		if spec := processGenerationSpec(n); len(spec) > 0 {
			item["spec"] = spec
		}
		if n.Data.CropRect.Width > 0 && n.Data.CropRect.Height > 0 {
			item["crop_w"] = n.Data.CropRect.Width
			item["crop_h"] = n.Data.CropRect.Height
		}
		rest = append(rest, item)
	}
	// 目录按原始分组组织，画布仍使用绝对坐标。只返回公开的组框 ID。
	publicGroups := make(map[string]bool, len(groups))
	for _, group := range groups {
		publicGroups[group["id"].(string)] = true
	}
	nodes := append(groups, rest...)
	for _, node := range nodes {
		id := node["id"].(string)
		if parent := byID[id].ParentNode; parent != id && publicGroups[parent] {
			node["parent_id"] = parent
		}
	}
	return nodes
}

type PublishedWorkProcess struct {
	Canvas map[string]any   `json:"canvas"`
	Nodes  []map[string]any `json:"nodes"`
	Edges  []map[string]any `json:"edges"`
}

func BuildWorkProcess(tx *gorm.DB, w *Work, cv *Canvas) (*PublishedWorkProcess, error) {
	var graph struct {
		Nodes []processGraphNode `json:"nodes"`
		Edges []struct {
			Source string `json:"source"`
			Target string `json:"target"`
		} `json:"edges"`
	}
	if cv.Graph != "" {
		if err := json.Unmarshal([]byte(cv.Graph), &graph); err != nil {
			return nil, err
		}
	}
	// 组内坐标是相对父组的。公开页不挂 parent，必须先换成画布绝对坐标，否则各组的子节点会叠在同一处。
	nodes := buildWorkProcessNodes(graph.Nodes)
	assetIDs := make([]int, 0, len(nodes))
	byNode := make(map[string]int, len(nodes))
	for _, n := range graph.Nodes {
		if n.Data.AssetId > 0 && n.Data.Content != "" && n.Data.Kind != "text" && n.Data.Kind != "group" {
			assetIDs = append(assetIDs, n.Data.AssetId)
			byNode[n.Id] = n.Data.AssetId
		}
	}
	assets := make(map[int]*Asset, len(assetIDs))
	if len(assetIDs) > 0 {
		var list []*Asset
		if err := tx.Where("user_id = ? AND id IN ?", w.UserId, assetIDs).Find(&list).Error; err != nil {
			return nil, err
		}
		for _, asset := range list {
			assets[asset.Id] = asset
		}
	}
	for _, node := range nodes {
		if asset := assets[byNode[node["id"].(string)]]; asset != nil && node["content"] == asset.Url {
			if info := processMediaInfo(asset, w.AssetId); len(info) > 0 {
				node["media"] = info
			}
		}
	}
	edges := make([]map[string]any, 0, len(graph.Edges))
	for _, e := range graph.Edges {
		edges = append(edges, map[string]any{"source": e.Source, "target": e.Target})
	}
	return &PublishedWorkProcess{
		Canvas: map[string]any{"id": cv.Id, "name": cv.Name, "updated_at": cv.UpdatedAt},
		Nodes:  nodes, Edges: edges,
	}, nil
}
