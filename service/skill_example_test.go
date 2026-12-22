package service

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestNormalizeSkillExample(t *testing.T) {
	got, msg := NormalizeSkillExample("  帮我做开箱  ")
	if msg != "" || got != "帮我做开箱" {
		t.Fatalf("got=%q msg=%q", got, msg)
	}
	if _, msg := NormalizeSkillExample(strings.Repeat("讲", SkillExampleMaxChars)); msg != "" {
		t.Fatalf("正好上限应通过：%s", msg)
	}
	if _, msg := NormalizeSkillExample(strings.Repeat("讲", SkillExampleMaxChars+1)); msg == "" {
		t.Fatal("超长例句应被拒绝")
	}
}

func TestNormalizeSkillExampleAssets(t *testing.T) {
	raw, err := NormalizeSkillExampleAssets(json.RawMessage(`[{"url":"https://cdn.example/a.png","name":"商品"}]`), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(raw, "商品") || !strings.Contains(raw, "https://cdn.example/a.png") {
		t.Fatalf("编码不对：%s", raw)
	}
	if !strings.Contains(raw, `"id"`) {
		t.Fatalf("应输出 id：%s", raw)
	}

	aliased, err := NormalizeSkillExampleAssets(json.RawMessage(`[{"id":9,"url":"https://cdn.example/b.png"}]`), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(aliased, `"id":9`) {
		t.Fatalf("id 没写进去：%s", aliased)
	}
	legacy, err := NormalizeSkillExampleAssets(json.RawMessage(`[{"asset_id":8,"url":"https://cdn.example/c.png"}]`), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(legacy, `"id":8`) {
		t.Fatalf("asset_id 应转成 id：%s", legacy)
	}

	empty, err := NormalizeSkillExampleAssets(nil, 0, 0)
	if err != nil || empty != "[]" {
		t.Fatalf("空值应为 []，got %q err=%v", empty, err)
	}

	if _, err := NormalizeSkillExampleAssets(json.RawMessage(`{"url":"x"}`), 0, 0); err == nil {
		t.Fatal("非数组应失败")
	}

	tooMany := `[
		{"url":"https://a/1.png"},{"url":"https://a/2.png"},{"url":"https://a/3.png"},
		{"url":"https://a/4.png"},{"url":"https://a/5.png"},{"url":"https://a/6.png"}
	]`
	if _, err := NormalizeSkillExampleAssets(json.RawMessage(tooMany), 0, 0); err == nil {
		t.Fatal("超过 5 张应失败")
	}
}
