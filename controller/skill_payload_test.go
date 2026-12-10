package controller

import (
	"strings"
	"testing"

	"easytv-api/service"
)

func TestUserSkillPayloadGuideAndPrompt(t *testing.T) {
	title := "叙事短片"
	empty := ""
	guide := "先确认时长和画幅，再输出分镜表。"
	p := userSkillPayload{Title: &title, Prompt: &empty, Guide: &guide}
	fields, msg := p.fields()
	if msg != "" {
		t.Fatal(msg)
	}
	if fields["prompt"] != "" {
		t.Fatalf("空模板应保留为空字符串，got %#v", fields["prompt"])
	}
	if fields["guide"] != guide {
		t.Fatalf("技能指令没写进字段：%#v", fields["guide"])
	}

	// 中文按字符计，不能按字节把还没到上限的正文拒掉
	runes := strings.Repeat("画", service.SkillPromptMaxChars)
	ok := userSkillPayload{Prompt: &runes}
	if _, msg := ok.fields(); msg != "" {
		t.Fatalf("正好 %d 个字符应通过，got %s", service.SkillPromptMaxChars, msg)
	}
	tooLong := runes + "。"
	bad := userSkillPayload{Prompt: &tooLong}
	if _, msg := bad.fields(); msg == "" {
		t.Fatal("超长模板应被拒绝")
	}
}
