package service

import (
	"strings"

	"easytv-api/model"
)

// SkillPromptMaxChars 旧提示词模板的长度上限（按字符，不按字节）。
const SkillPromptMaxChars = 4000

// SkillGuideMaxChars 技能指令的长度上限。
// 指令是一整份 Markdown 手册，要装得下分镜流程；列类型用 mediumtext。
const SkillGuideMaxChars = 30000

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
