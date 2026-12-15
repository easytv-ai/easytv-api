package service

import (
	"archive/zip"
	"bytes"
	"strings"
	"testing"
)

func TestParseSkillMarkdownFrontmatter(t *testing.T) {
	raw := "---\nname: 商品开箱\ndescription: 根据商品图做开箱短片\ncategory: 电商\n---\n\n先确认商品再分镜。"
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
