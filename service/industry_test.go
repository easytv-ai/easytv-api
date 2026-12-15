package service

import (
	"easytv-api/model"
	"strings"
	"testing"
)

func TestIndustryPrompt(t *testing.T) {
	in := AgentPromptInput{Question: "试拍", SkillTitle: "商品展示", SkillGuide: "先拍包装"}
	if strings.Contains(BuildAgentPrompt(in), "【创作行业】") {
		t.Fatal("missing industry should not add guidance")
	}
	in.Industry = industryContext(model.Industry{Name: "电商", Ratio: "9:16", Guide: "不要虚构卖点"})
	prompt := BuildAgentPrompt(in)
	for _, part := range []string{"【创作行业】", "电商", "9:16", "不要虚构卖点", "商品展示", "试拍"} {
		if !strings.Contains(prompt, part) {
			t.Errorf("missing %s", part)
		}
	}
}
