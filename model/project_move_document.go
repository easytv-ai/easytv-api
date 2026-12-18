package model

import (
	"encoding/json"
	"strconv"
	"strings"
)

// 只复制可识别的当前文档。任务和分享状态不属于新项目。未识别字段中的
// 地址、内嵌资源和主体历史版本无法按当前空间核验，拒绝整份复制。
func copyDocumentSupported(v any, kind string) bool {
	root, ok := v.(map[string]any)
	if !ok {
		return false
	}
	if kind == "canvas" {
		if _, ok := root["nodes"].([]any); !ok {
			return false
		}
		for k := range root {
			if k != "nodes" && k != "edges" && k != "viewport" {
				return false
			}
		}
	}
	_, ok = projectCopyValue(v, "", nil)
	return ok
}

func copyProjectDocument(raw string, ids map[int]int) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	var v any
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&v) != nil {
		return "", ErrProjectMoveBlocked
	}
	value, ok := projectCopyValue(v, "", ids)
	if !ok {
		return "", ErrProjectMoveBlocked
	}
	data, err := json.Marshal(value)
	return string(data), err
}

// nil 映射为只读预检。执行时按与预检相同的规则重写嵌套的 ID 和数组。
func projectCopyValue(v any, key string, ids map[int]int) (any, bool) {
	switch x := v.(type) {
	case map[string]any:
		for k, value := range x {
			name := strings.ToLower(strings.ReplaceAll(k, "_", ""))
			switch {
			case strings.HasPrefix(name, "task"), strings.HasPrefix(name, "share"), strings.HasSuffix(name, "jobid"),
				name == "selected", name == "userid", name == "teamid", name == "projectid", name == "canvasid",
				name == "viralassembly", name == "matrix", name == "mediaaction", name == "token":
				if ids != nil {
					delete(x, k)
				}
				continue
			case name == "history", name == "versions", name == "snapshots", name == "subjectversions", name == "subjectlooks":
				if obj, ok := value.(map[string]any); ok && len(obj) == 0 {
					continue
				}
				return nil, false
			}
			replaced, ok := projectCopyValue(value, name, ids)
			if !ok {
				return nil, false
			}
			if ids != nil {
				x[k] = replaced
			}
		}
	case []any:
		for i, value := range x {
			replaced, ok := projectCopyValue(value, key, ids)
			if !ok {
				return nil, false
			}
			if ids != nil {
				x[i] = replaced
			}
		}
	case string, json.Number:
		raw, isString := v.(string)
		if !isString {
			raw = v.(json.Number).String()
		}
		raw = strings.TrimSpace(raw)
		if strings.HasSuffix(key, "assetid") || strings.HasSuffix(key, "assetids") {
			id, _ := strconv.Atoi(raw)
			if newID := ids[id]; newID > 0 {
				if isString {
					return strconv.Itoa(newID), true
				}
				return newID, true
			}
		} else if isString && raw != "" {
			lower := strings.ToLower(raw)
			if strings.Contains(lower, "/share/") || strings.Contains(lower, "data:") || strings.Contains(lower, "blob:") {
				return nil, false
			}
			media := key == "src" || strings.HasSuffix(key, "url") || strings.HasSuffix(key, "urls") ||
				key == "content" && (strings.HasPrefix(raw, "https://") || strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "/upload/"))
			if !media && (strings.Contains(lower, "://") || strings.Contains(lower, "/upload/") || strings.HasPrefix(raw, "//")) {
				return nil, false
			}
		}
	}
	return v, true
}
