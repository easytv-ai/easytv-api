package providers

import (
	"encoding/json"
	"errors"
	"strings"
)

// 只在官方目录补充公开展示信息。请求生成仍走原网关，备用站永远不接收令牌。
func catalogModelDetail(baseURL, path, apiKey, name, lang string) (*GatewayModelDetail, error) {
	d, err := fetchModelDetail(baseURL, path, apiKey, name, lang)
	official := path == "/pricing/detail" && isOfficialEasyAPICatalog(baseURL)
	if official && imageOutputTokens[name] > 0 && (errors.Is(err, errGatewayNotFound) || (d != nil && !hasImageParams(d.Params))) {
		other, fallbackErr := readModelDetail(publicImageCatalog, path, "", name, lang)
		if fallbackErr == nil {
			if other.ParamsSource == "" && hasImageParams(other.Params) {
				other.ParamsSource = "easyai"
			}
			if d == nil {
				d, err = other, nil
				d.DetailSource = "easyai"
			} else if hasImageParams(other.Params) {
				d.Params, d.ParamsSource = other.Params, other.ParamsSource
			}
		}
	}
	if err != nil {
		return nil, err
	}
	if official || (strings.TrimRight(baseURL, "/") == publicImageCatalog && path == "/pricing/detail") {
		completeImageParams(d)
	}
	return d, nil
}

func hasImageParams(raw json.RawMessage) bool {
	var categories map[string]gatewayParamCategory
	if json.Unmarshal(raw, &categories) != nil {
		return false
	}
	for _, key := range []string{"image", "images", "image_generation"} {
		if len(categories[key].Properties) > 0 {
			return true
		}
	}
	return false
}

// 老网关缺参数，新网关提供基础字段。两者都按提交端实际尺寸给出预设，
// 已有的模型专属声明优先，不向自建网关或其他模型套用这些档位。
func completeImageParams(d *GatewayModelDetail) {
	var levels []string
	defaultSize := "1024x1024"
	switch d.Model {
	case "gemini-3.1-flash-lite-image":
		levels = []string{"1K"}
	case "gemini-3.1-flash-image":
		levels = []string{"0.5K", "1K", "2K", "4K"}
	case "seedream-5.0-lite":
		levels = []string{"2K"}
		defaultSize = "2048x2048"
	default:
		return
	}
	if d.ParamsSource != "compatibility" && hasImageParams(d.Params) {
		return
	}
	var sizes []string
	for _, level := range levels {
		for _, ratio := range []string{"1:1", "16:9", "9:16"} {
			if level == "0.5K" && ratio != "1:1" {
				continue
			}
			sizes = append(sizes, imageSizeFor(d.Model, ratio, level))
		}
	}
	d.Params, _ = json.Marshal(map[string]any{"image": map[string]any{
		"input": []string{"text", "image"}, "output": []string{"image"},
		"properties": map[string]any{
			"prompt": map[string]any{"type": "string", "required": true},
			"n":      map[string]any{"type": "integer", "default": 1, "min": 1, "max": 1},
			"size":   map[string]any{"type": "string", "default": defaultSize, "enum": sizes},
		},
	}})
	d.ParamsSource = "compatibility"
}
