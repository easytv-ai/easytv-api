package controller

import (
	"encoding/json"
	"strings"
	"testing"

	"easytv-api/model"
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

func TestUserSkillPayloadExample(t *testing.T) {
	example := "帮我把 [[商品:这件外套]] 做成开箱短片"
	p := userSkillPayload{Example: &example}
	f := map[string]any{}
	if msg := p.attachExample(f, 0, 0); msg != "" {
		t.Fatal(msg)
	}
	if f["example"] != example {
		t.Fatalf("例句没写进字段：%#v", f["example"])
	}

	tooLong := strings.Repeat("讲", service.SkillExampleMaxChars+1)
	long := userSkillPayload{Example: &tooLong}
	if msg := long.attachExample(map[string]any{}, 0, 0); msg == "" {
		t.Fatal("超长例句应被拒绝")
	}

	assets := json.RawMessage(`[{"url":"https://cdn.example/a.png","name":"商品图"}]`)
	withAssets := userSkillPayload{ExampleAssets: assets}
	f = map[string]any{}
	if msg := withAssets.attachExample(f, 0, 0); msg != "" {
		t.Fatal(msg)
	}
	if got, _ := f["example_assets"].(string); !strings.Contains(got, "商品图") {
		t.Fatalf("示例图没写进字段：%#v", f["example_assets"])
	}

	tooMany := userSkillPayload{ExampleAssets: json.RawMessage(`[
		{"url":"https://a/1.png"},{"url":"https://a/2.png"},{"url":"https://a/3.png"},
		{"url":"https://a/4.png"},{"url":"https://a/5.png"},{"url":"https://a/6.png"}
	]`)}
	if msg := tooMany.attachExample(map[string]any{}, 0, 0); msg == "" {
		t.Fatal("超过 5 张示例图应被拒绝")
	}
}

func TestWriteInferredUserFacingFillsEmpty(t *testing.T) {
	f := map[string]any{"guide": "先确认商品再分镜。", "example": ""}
	d := &service.SkillDraft{Description: "开箱短片", Howto: "一张商品图", Output: "15 秒片子", Example: "帮我开箱"}
	writeInferredUserFacing(f, nil, d)
	if f["example"] != "帮我开箱" || f["howto"] != "一张商品图" || f["description"] != "开箱短片" {
		t.Fatalf("%#v", f)
	}

	keep := map[string]any{"example": "我写的"}
	writeInferredUserFacing(keep, nil, d)
	if keep["example"] != "我写的" {
		t.Fatalf("不该覆盖已有例句：%#v", keep)
	}

	cur := &model.Skill{Example: "线上例句"}
	omit := map[string]any{"guide": "步骤"}
	writeInferredUserFacing(omit, cur, d)
	if _, ok := omit["example"]; ok {
		t.Fatalf("线上已有例句时不该写入：%#v", omit)
	}
}

func TestAdminSkillPayloadExample(t *testing.T) {
	example := "帮我把 [[场景:咖啡馆]] 拍成一支 15 秒广告"
	p := skillPayload{Example: &example, ExampleAssets: json.RawMessage(`[{"url":"https://cdn.example/b.png"}]`)}
	fields, msg := p.fields()
	if msg != "" {
		t.Fatal(msg)
	}
	if fields["example"] != example {
		t.Fatalf("后台例句没写进字段：%#v", fields["example"])
	}
	got, _ := fields["example_assets"].(string)
	if !strings.Contains(got, "https://cdn.example/b.png") {
		t.Fatalf("后台示例图没写进字段：%#v", fields["example_assets"])
	}
}
