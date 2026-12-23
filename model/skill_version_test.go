package model

import "testing"

func TestSkillVersionCopiesExample(t *testing.T) {
	s := &Skill{
		Title:         "开箱",
		Guide:         "先确认商品再分镜。",
		Example:       "帮我把 [[商品:这件外套]] 做成开箱短片",
		ExampleAssets: `[{"asset_id":9,"url":"https://cdn.example/a.png","name":"商品"}]`,
	}
	v := skillVersion(s, "draft", nil)
	if v.Example != s.Example || v.ExampleAssets != s.ExampleAssets {
		t.Fatalf("快照应带上例句和示例图：%+v", v)
	}
	if v.Guide != s.Guide {
		t.Fatalf("guide 仍应快照：%q", v.Guide)
	}

	next := skillVersion(s, "draft", map[string]any{"example": "换一句"})
	if next.Example != "换一句" {
		t.Fatalf("变更应覆盖例句：%q", next.Example)
	}
	if next.ExampleAssets != s.ExampleAssets {
		t.Fatalf("未改的示例图应沿用：%q", next.ExampleAssets)
	}

	dst := &Skill{Guide: "不该被当例句"}
	v.apply(dst)
	if dst.Example != s.Example || dst.ExampleAssets != s.ExampleAssets {
		t.Fatalf("apply 没带上例句：%+v", dst)
	}
	if string(dst.ExampleAssetsView) == "" || string(dst.ExampleAssetsView) == "null" {
		t.Fatalf("apply 后 example_assets 视图应是数组：%s", dst.ExampleAssetsView)
	}

	fields := map[string]any{}
	v.publishInto(fields)
	if fields["example"] != s.Example || fields["example_assets"] != s.ExampleAssets {
		t.Fatalf("publishInto 缺字段：%v", fields)
	}
}

func TestSkillExampleAssetsEmptyView(t *testing.T) {
	s := &Skill{}
	s.attachExampleAssets()
	if string(s.ExampleAssetsView) != "[]" {
		t.Fatalf("空示例图应是 []：%s", s.ExampleAssetsView)
	}
}
