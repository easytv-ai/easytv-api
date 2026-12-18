package model

import (
	"encoding/json"
	"strconv"
	"strings"

	"gorm.io/gorm"
)

// WorkCloneHint 单独保存估价所需信息，既不进入复制画布，也不保存任务 ID、主体 ID 或提示词。
type WorkCloneHint struct {
	Type        string `json:"type,omitempty"`
	Model       string `json:"model,omitempty"`
	Params      string `json:"params,omitempty"`
	HasSubjects bool   `json:"has_subjects,omitempty"`
}

func clonePricingParams(raw string) string {
	var params map[string]any
	if json.Unmarshal([]byte(raw), &params) != nil {
		return ""
	}
	clean := map[string]any{}
	for _, key := range []string{"duration", "resolution", "size", "clarity", "ratio", "mode", "width", "height", "scale", "quality", "audio", "generate_audio", "edit", "seconds", "speed"} {
		switch v := params[key].(type) {
		case float64, bool:
			clean[key] = v
		case string:
			if len(v) <= 64 && !strings.Contains(v, "://") && !strings.HasPrefix(v, "/") {
				clean[key] = v
			}
		}
	}
	data, _ := json.Marshal(clean)
	return string(data)
}

func freezeCloneHints(tx *gorm.DB, cv *Canvas) (string, error) {
	var graph struct {
		Nodes []struct {
			ID   string `json:"id"`
			Data struct {
				Task     any `json:"taskId"`
				Subjects any `json:"subjectIds"`
				Model    any `json:"model"`
			} `json:"data"`
		} `json:"nodes"`
	}
	if cv.Graph == "" {
		return "", nil
	}
	if err := json.Unmarshal([]byte(cv.Graph), &graph); err != nil {
		return "", err
	}
	hints := map[string]WorkCloneHint{}
	taskNodes := map[int][]string{}
	ids := []int{}
	for _, n := range graph.Nodes {
		if subjects, ok := n.Data.Subjects.([]any); ok && len(subjects) > 0 {
			hints[n.ID] = WorkCloneHint{HasSubjects: true}
		}
		if name, _ := n.Data.Model.(string); strings.TrimSpace(name) != "" {
			continue
		}
		var id int
		switch value := n.Data.Task.(type) {
		case float64:
			id = int(value)
		case string:
			id, _ = strconv.Atoi(value)
		}
		if id <= 0 {
			continue
		}
		if len(taskNodes[id]) == 0 {
			ids = append(ids, id)
		}
		taskNodes[id] = append(taskNodes[id], n.ID)
	}
	if len(ids) > 0 {
		var rows []GenerationTask
		if err := tx.Select("id,type,model,params").Where("user_id=? AND id IN ?", cv.UserId, ids).Find(&rows).Error; err != nil {
			return "", err
		}
		for _, task := range rows {
			for _, node := range taskNodes[task.Id] {
				hint := hints[node]
				hint.Type, hint.Model, hint.Params = task.Type, task.Model, clonePricingParams(task.Params)
				hints[node] = hint
			}
		}
	}
	if len(hints) == 0 {
		return "", nil
	}
	data, err := json.Marshal(hints)
	return string(data), err
}
