package service

import (
	"strings"
	"testing"

	"easytv-api/model"
)

func TestDeriveSkillFacingFromCallSentence(t *testing.T) {
	guide := `你是短视频拉片导演。用户给一条参考视频或口述它的内容时调用；没有参考就不要开工。

1. 先复述你看到的结构。
2. 问清复刻时要换掉的主体。
3. 按原片段落出新分镜。交付「时间区间、景别、画面、口播」。`
	scene, howto, output := DeriveSkillFacing("爆款拉片复刻", "拆解一条爆款再复刻", "自媒体创作", guide)
	if scene != "用户给一条参考视频或口述它的内容时" {
		t.Fatalf("scene=%q", scene)
	}
	if howto != "准备一条参考视频或口述它的内容" {
		t.Fatalf("howto=%q", howto)
	}
	if output != "「时间区间、景别、画面、口播」" {
		t.Fatalf("output=%q", output)
	}
}

func TestDeriveSkillFacingHeadings(t *testing.T) {
	guide := `# 开箱

## 使用场景
有一张商品图，要做开箱短片

## 如何使用
准备商品图和一句卖点

## 输出结果
15 秒开箱分镜`
	scene, howto, output := DeriveSkillFacing("商品开箱", "", "商业广告", guide)
	if scene != "有一张商品图，要做开箱短片" {
		t.Fatalf("scene=%q", scene)
	}
	if howto != "准备商品图和一句卖点" {
		t.Fatalf("howto=%q", howto)
	}
	if output != "15 秒开箱分镜" {
		t.Fatalf("output=%q", output)
	}
}

func TestDeriveSkillFacingDeliverWhen(t *testing.T) {
	guide := `你是电商海报美术指导。用户给了一张要借鉴的海报和一张商品实物图、要出同款版式新图时调用。

4. 交付时同时给：一句新主标题、一句副标题、底部左右卖点各一句、以及完整画面提示词。`
	scene, howto, output := DeriveSkillFacing("爆款海报套版换商品", "", "商业广告", guide)
	if !strings.Contains(scene, "海报") {
		t.Fatalf("scene=%q", scene)
	}
	if howto != "准备一张要借鉴的海报和一张商品实物图" {
		t.Fatalf("howto=%q", howto)
	}
	if output != "一句新主标题、一句副标题、底部左右卖点各一句、以及完整画面提示词" {
		t.Fatalf("output=%q", output)
	}
}

func TestDeriveSkillFacingIgnoresJiaodie(t *testing.T) {
	guide := `你是护肤品广告导演。用户要用一尊雕像拍修复变美短广告时调用。

1. 先确认文物角色图和产品包装图。
2. 双手交叠腹前，顶光垂直打下，背景昏暗并虚化其他展品和玻璃反光。
3. 交付分镜时每段写：时间区间、景别、运镜。`
	_, _, output := DeriveSkillFacing("文物复活护肤广告", "", "商业广告", guide)
	if strings.Contains(output, "交叠腹前") {
		t.Fatalf("误把交叠当交付: %q", output)
	}
	if !strings.Contains(output, "分镜") {
		t.Fatalf("output=%q", output)
	}
}

func TestDeriveSkillFacingFallback(t *testing.T) {
	scene, howto, output := DeriveSkillFacing("电影镜头", "把场景拆成镜头", "专业影视", "按步骤写镜头表。")
	if scene != "把场景拆成镜头" {
		t.Fatalf("scene=%q", scene)
	}
	if howto == "" || output == "" {
		t.Fatalf("howto/output empty: %q / %q", howto, output)
	}
}

func TestFillSkillFacingFromGuideKeepsExisting(t *testing.T) {
	d := &SkillDraft{Scene: "已有场景", Guide: "用户要做海报时调用。先问画幅。交付海报提示词。"}
	FillSkillFacingFromGuide(d, false)
	if d.Scene != "已有场景" {
		t.Fatalf("不该覆盖 scene: %q", d.Scene)
	}
	if d.Howto == "" || d.Output == "" {
		t.Fatalf("空字段没补上: %+v", d)
	}
}

func TestSkillFacingUpdatesOnlyEmpty(t *testing.T) {
	s := &model.Skill{
		Title: "测试", Description: "简介",
		Guide: "用户要出分镜时调用。先问时长。交付分镜表。",
		Scene: "已有场景",
	}
	u := SkillFacingUpdates(s)
	if u["scene"] != nil {
		t.Fatalf("不该改 scene: %#v", u)
	}
	if u["howto"] == nil || u["output"] == nil {
		t.Fatalf("缺 howto/output: %#v", u)
	}
}
