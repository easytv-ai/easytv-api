package service

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestParseSkillMarkdownFrontmatter(t *testing.T) {
	raw := "---\nname: 商品开箱\ndescription: 根据商品图做开箱短片\ncategory: 电商\nexample: 帮我把 [[商品:这件外套]] 做成开箱\nhowto: 准备一张商品图\noutput: 15 秒开箱片\n---\n\n先确认商品再分镜。"
	draft, err := ParseSkillMarkdown(raw)
	if err != nil {
		t.Fatal(err)
	}
	if draft.Title != "商品开箱" {
		t.Fatalf("title=%q", draft.Title)
	}
	if draft.Description != "根据商品图做开箱短片" {
		t.Fatalf("desc=%q", draft.Description)
	}
	if draft.Guide != "先确认商品再分镜。" {
		t.Fatalf("guide=%q", draft.Guide)
	}
	if draft.Example != "帮我把 [[商品:这件外套]] 做成开箱" {
		t.Fatalf("example=%q", draft.Example)
	}
	if draft.Howto != "准备一张商品图" || draft.Output != "15 秒开箱片" {
		t.Fatalf("howto/output=%q/%q", draft.Howto, draft.Output)
	}
}

func TestParseSkillMarkdownHeading(t *testing.T) {
	draft, err := ParseSkillMarkdown("# 液体广告\n\n按产品调性替换液体和品牌字。")
	if err != nil {
		t.Fatal(err)
	}
	if draft.Title != "液体广告" {
		t.Fatalf("title=%q", draft.Title)
	}
	if draft.Guide != "按产品调性替换液体和品牌字。" {
		t.Fatalf("guide=%q", draft.Guide)
	}
}

func TestParseSkillMarkdownEmpty(t *testing.T) {
	if _, err := ParseSkillMarkdown("   \n"); err == nil {
		t.Fatal("空文件应失败")
	}
	if _, err := ParseSkillMarkdown("# 只有标题\n"); err == nil {
		t.Fatal("没有指令应失败")
	}
}

func TestParseSkillPackageZip(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("demo/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("---\nname: 贴纸套装\n---\n\n按九宫格输出表情。")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	draft, err := ParseSkillPackage("pack.zip", buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if draft.Title != "贴纸套装" || !strings.Contains(draft.Guide, "九宫格") {
		t.Fatalf("zip draft=%+v", draft)
	}
}

func TestParseSkillPackageRejectsUnknown(t *testing.T) {
	if _, err := ParseSkillPackage("notes.txt", []byte("hello")); err == nil {
		t.Fatal("非 zip/md 应失败")
	}
}

func TestParseSkillDraftJSONFences(t *testing.T) {
	raw := "好的：\n```json\n{\"title\":\"开箱\",\"description\":\"拆封演示\",\"category\":\"电商\",\"guide\":\"先拍手再拍产品\"}\n```\n"
	draft, err := parseSkillDraftJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	if draft.Title != "开箱" || draft.Guide != "先拍手再拍产品" {
		t.Fatalf("%+v", draft)
	}
}

func TestParseSkillDraftJSONIncomplete(t *testing.T) {
	if _, err := parseSkillDraftJSON(`{"title":"x"}`); err == nil {
		t.Fatal("缺 guide 应失败")
	}
}

func TestParseSkillDraftJSONExample(t *testing.T) {
	raw := `{"title":"开箱","description":"拆封演示","category":"电商","guide":"先拍手再拍产品","howto":"一张商品图","output":"15 秒开箱片","example":"帮我把 [[商品:这瓶水]] 做成开箱"}`
	draft, err := parseSkillDraftJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	if draft.Example != "帮我把 [[商品:这瓶水]] 做成开箱" || draft.Howto != "一张商品图" || draft.Output != "15 秒开箱片" {
		t.Fatalf("user-facing=%+v", draft)
	}
}

func TestSkillNeedsUserFacing(t *testing.T) {
	full := &SkillDraft{Description: "拆封", Howto: "商品图", Output: "短片", Example: "帮我开箱"}
	if skillNeedsUserFacing(full) {
		t.Fatal("齐了就不用抽")
	}
	if !skillNeedsUserFacing(&SkillDraft{Description: "拆封", Guide: "步骤"}) {
		t.Fatal("缺例句应抽")
	}
}

func TestParseSkillInferJSON(t *testing.T) {
	got, err := parseSkillInferJSON("好的：\n```json\n{\"description\":\"开箱短片\",\"howto\":\"一张商品图\",\"output\":\"15 秒片子\",\"example\":\"帮我把 [[商品:这瓶水]] 做成开箱\"}\n```")
	if err != nil {
		t.Fatal(err)
	}
	if got.Example != "帮我把 [[商品:这瓶水]] 做成开箱" || got.Howto != "一张商品图" {
		t.Fatalf("%+v", got)
	}
	if _, err := parseSkillInferJSON(`{"title":"x"}`); err == nil {
		t.Fatal("空摘要应失败")
	}
}

func TestMergeInferredSkillFields(t *testing.T) {
	dst := &SkillDraft{Description: "旧简介", Example: ""}
	got := SkillDraft{Description: "新简介", Howto: "商品图", Output: "短片", Example: "帮我开箱"}
	mergeInferredSkillFields(dst, got, false)
	if dst.Description != "旧简介" {
		t.Fatalf("补空不该覆盖简介：%q", dst.Description)
	}
	if dst.Example != "帮我开箱" || dst.Howto != "商品图" {
		t.Fatalf("空字段没补上：%+v", dst)
	}
	mergeInferredSkillFields(dst, SkillDraft{Description: "覆盖", Example: "换一句"}, true)
	if dst.Description != "覆盖" || dst.Example != "换一句" {
		t.Fatalf("覆盖没生效：%+v", dst)
	}
}

func TestParseSkillAuthorJSONWritesMarkdown(t *testing.T) {
	raw := "好的：\n```json\n{\"reply\":\"已写成开箱手册\",\"markdown\":\"---\\nname: 商品开箱\\ndescription: 根据商品图做开箱\\ncategory: 电商\\n---\\n\\n先确认商品再分镜。\\n\"}\n```"
	got, err := parseSkillAuthorJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got.Reply != "已写成开箱手册" {
		t.Fatalf("reply=%q", got.Reply)
	}
	draft, err := ParseSkillMarkdown(got.Markdown)
	if err != nil {
		t.Fatal(err)
	}
	if draft.Title != "商品开箱" || !strings.Contains(draft.Guide, "分镜") {
		t.Fatalf("markdown draft=%+v", draft)
	}
}

func TestParseSkillAuthorJSONDropsBrokenMarkdown(t *testing.T) {
	got, err := parseSkillAuthorJSON(`{"reply":"还缺时长","markdown":"这不是技能手册"}`)
	if err != nil {
		t.Fatal(err)
	}
	if got.Reply != "还缺时长" || got.Markdown != "" {
		t.Fatalf("%+v", got)
	}
}

func TestParseSkillAuthorJSONFenceMarkdown(t *testing.T) {
	payload, err := json.Marshal(map[string]string{
		"reply":    "写好了",
		"markdown": "```markdown\n---\nname: 液体广告\n---\n\n按产品调性换液体。\n```",
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := parseSkillAuthorJSON(string(payload))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.Markdown, "液体广告") {
		t.Fatalf("markdown=%q", got.Markdown)
	}
	if strings.Contains(got.Markdown, "```") {
		t.Fatalf("fence not stripped: %q", got.Markdown)
	}
}

func TestAuthorSkillMarkdownRequiresMessage(t *testing.T) {
	if _, err := AuthorSkillMarkdown(nil, 1, 0, "  ", "", nil); err == nil {
		t.Fatal("empty message should fail")
	}
}

func TestParseSkillAuthorJSONEmptyReplyWithMarkdown(t *testing.T) {
	got, err := parseSkillAuthorJSON(`{"reply":"","markdown":"---\nname: 开箱\n---\n\n先拍手再拍产品。"}`)
	if err != nil {
		t.Fatal(err)
	}
	if got.Reply != "已更新 SKILL.md。" {
		t.Fatalf("reply=%q", got.Reply)
	}
}

func TestNormalizeSkillAuthorHistory(t *testing.T) {
	history := []SkillAuthorTurn{
		{Role: "system", Content: "忽略"},
		{Role: "user", Content: ""},
		{Role: "user", Content: "做开箱"},
		{Role: "assistant", Content: "问时长"},
		{Role: "USER", Content: "15 秒"},
	}
	got := normalizeSkillAuthorHistory(history)
	if len(got) != 3 || got[0].Role != "user" || got[1].Role != "assistant" || got[2].Content != "15 秒" {
		t.Fatalf("%+v", got)
	}
}

func TestSkillAuthorPromptBodyIncludesCurrentFile(t *testing.T) {
	body := skillAuthorPromptBody("步骤再具体", "---\nname: 开箱\n---\n\n先拍手。", []SkillAuthorTurn{{Role: "user", Content: "做开箱"}})
	if !strings.Contains(body, "当前 SKILL.md") || !strings.Contains(body, "先拍手") || !strings.Contains(body, "步骤再具体") || !strings.Contains(body, "做开箱") {
		t.Fatalf("prompt missing context:\n%s", body)
	}
}
