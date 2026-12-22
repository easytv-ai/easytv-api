package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"easytv-api/model"
)

// SkillPromptMaxChars 旧提示词模板的长度上限（按字符，不按字节）。
const SkillPromptMaxChars = 4000

// SkillGuideMaxChars 技能指令的长度上限。
// 指令是一整份 Markdown 手册，要装得下分镜流程；列类型用 mediumtext。
const SkillGuideMaxChars = 30000

// SkillExampleMaxChars 试一试例句上限。不把旧 guide 回填进来。
const SkillExampleMaxChars = 4000

// SkillExampleAssetMax 试一试示例图最多张数。
const SkillExampleAssetMax = 5

// NormalizeSkillExample 校验试一试例句。空字符串合法，旧数据保持为空。
func NormalizeSkillExample(s string) (string, string) {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > SkillExampleMaxChars {
		return "", fmt.Sprintf("试一试例句不能超过 %d 字符", SkillExampleMaxChars)
	}
	return s, ""
}

type skillExampleAssetIn struct {
	Id      int    `json:"id"`
	AssetId int    `json:"asset_id"`
	URL     string `json:"url"`
	Name    string `json:"name"`
}

// NormalizeSkillExampleAssets 校验并编码示例图。userId>0 时校验素材属于当前空间。
func NormalizeSkillExampleAssets(raw json.RawMessage, userId, teamId int) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "[]", nil
	}
	var items []skillExampleAssetIn
	if err := json.Unmarshal(raw, &items); err != nil {
		return "", errors.New("示例图格式无效")
	}
	if len(items) > SkillExampleAssetMax {
		return "", fmt.Errorf("示例图最多 %d 张", SkillExampleAssetMax)
	}
	out := make([]model.SkillExampleAsset, 0, len(items))
	for i := range items {
		id := items[i].Id
		if id == 0 {
			id = items[i].AssetId
		}
		url := strings.TrimSpace(items[i].URL)
		name := strings.TrimSpace(items[i].Name)
		if id == 0 && url == "" {
			continue
		}
		if userId > 0 {
			urlArg := url
			resolved, err := ResolveAssetMedia(userId, teamId, &id, model.AssetTypeImage, &urlArg)
			if err != nil {
				return "", err
			}
			if resolved != nil {
				url = strings.TrimSpace(*resolved)
			}
		}
		if url == "" {
			return "", errors.New("示例图缺少地址")
		}
		if utf8.RuneCountInString(name) > 100 {
			name = string([]rune(name)[:100])
		}
		out = append(out, model.SkillExampleAsset{Id: id, URL: url, Name: name})
	}
	if len(out) > SkillExampleAssetMax {
		return "", fmt.Errorf("示例图最多 %d 张", SkillExampleAssetMax)
	}
	b, err := json.Marshal(out)
	if err != nil {
		return "", errors.New("示例图格式无效")
	}
	return string(b), nil
}

// ApplySkillGuide 把技能指令与旧的输出格式拼到提示词最前面。
//
// 调用方负责只对文本任务使用：图片 / 视频的提示词直接送进模型，
// 混入导演流程只会把画面带偏。
func ApplySkillGuide(s *model.Skill, prompt string) string {
	if s == nil {
		return prompt
	}
	guide := strings.TrimSpace(s.Guide)
	format := strings.TrimSpace(s.OutputFormat)
	if guide == "" && format == "" {
		return prompt
	}
	var b strings.Builder
	if guide != "" {
		b.WriteString("【技能指令】\n")
		b.WriteString(guide)
		b.WriteString("\n\n")
	}
	if format != "" {
		b.WriteString("【输出格式】\n")
		b.WriteString(format)
		b.WriteString("\n\n")
	}
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return strings.TrimSpace(b.String())
	}
	b.WriteString("【用户需求】\n")
	b.WriteString(prompt)
	return b.String()
}
