package service

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"easytv-api/model"
)

// SkillSceneByCategory 官方分类对应的默认使用场景，给旧数据回填。
var SkillSceneByCategory = map[string]string{
	"短剧漫剧":  "东方美学短剧、国风电视剧",
	"专业影视":  "电影感短片、概念预告",
	"商业广告":  "品牌广告、产品植入成片",
	"动漫游戏":  "游戏过场、赛博短片",
	"音乐MV":  "现场卡点、情绪 MV",
	"自媒体创作": "口播、人物纪实",
	"通用技能":  "分镜脚本、提词成片",
	"发现":    "从一张图扩写成短片",
}

var (
	reWhenCalled = regexp.MustCompile(`用户(.{4,80}?)时调用`)
	reUserGives  = regexp.MustCompile(`用户(?:给了?|上传)(.{4,60}?)(?:时调用|[，。；、])`)
	reFirstAsk   = regexp.MustCompile(`(?m)^(?:\d+[\.、]\s*)?先(?:问清?|确认|要|定)[:：]?(.{4,70}?)[。；]`)
	reDeliverWhen = regexp.MustCompile(`交付时(?:同时给[:：]?)?(.{4,120}?)[。；]`)
	reDeliverQuote = regexp.MustCompile(`交付([「『"].{4,80}?[」』"])`)
	reDeliverColon = regexp.MustCompile(`(?:交付|输出)[:：](.{4,100}?)[。；]`)
	reDeliverNoun  = regexp.MustCompile(`交付([^。；]{0,24}(?:分镜|脚本|提示词|镜头表|成片|海报)[^。；]{0,80})[。；]`)
	reWriteAs      = regexp.MustCompile(`(?:写成|写出)(.{4,70}?)[。；]`)
)

var sceneHeadings = []string{"使用场景", "什么时候用", "何时使用", "适用场景", "适用"}
var howtoHeadings = []string{"如何使用", "需要什么输入", "输入", "准备", "怎么用"}
var outputHeadings = []string{"输出结果", "输出内容", "产出什么", "产出", "交付"}

const (
	skillSceneMax  = 200
	skillHowtoMax  = 500
	skillOutputMax = 500
)

func clipFacing(s string, n int) string {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, "；;，,。.")
	if s == "" || n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func firstFacing(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func skillHeadingBody(guide, heading string) string {
	lines := strings.Split(strings.ReplaceAll(guide, "\r\n", "\n"), "\n")
	var b strings.Builder
	in := false
	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "#") {
			title := strings.TrimSpace(strings.TrimLeft(trim, "#"))
			title = strings.TrimSpace(strings.Split(title, "（")[0])
			if in {
				break
			}
			if strings.EqualFold(title, heading) {
				in = true
				continue
			}
			continue
		}
		if in && trim != "" {
			if b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteString(trim)
			if utf8.RuneCountInString(b.String()) >= 160 {
				break
			}
		}
	}
	return strings.TrimSpace(b.String())
}

func skillSection(guide string, names []string) string {
	for _, name := range names {
		if body := skillHeadingBody(guide, name); body != "" {
			return body
		}
	}
	return ""
}

func extractWhenCalled(guide string) string {
	m := reWhenCalled.FindStringSubmatch(guide)
	if len(m) < 2 {
		return ""
	}
	body := strings.TrimSpace(m[1])
	body = strings.Trim(body, "，,；; ")
	if body == "" {
		return ""
	}
	return "用户" + body + "时"
}

func extractHowto(guide string) string {
	if m := reUserGives.FindStringSubmatch(guide); len(m) >= 2 {
		body := strings.TrimSpace(m[1])
		body = strings.Trim(body, "，,；; ")
		if body != "" {
			return "准备" + body
		}
	}
	if m := reFirstAsk.FindStringSubmatch(guide); len(m) >= 2 {
		body := strings.TrimSpace(m[1])
		body = strings.Trim(body, "，,；; ")
		if body != "" {
			return "先确认" + body
		}
	}
	return ""
}

func cleanFacingPiece(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, "，,；; ")
	s = strings.TrimPrefix(s, "同时给：")
	s = strings.TrimPrefix(s, "同时给:")
	return strings.TrimSpace(s)
}

func extractOutput(guide string) string {
	for _, re := range []*regexp.Regexp{reDeliverWhen, reDeliverQuote, reDeliverColon, reDeliverNoun, reWriteAs} {
		if m := re.FindStringSubmatch(guide); len(m) >= 2 {
			if body := cleanFacingPiece(m[1]); body != "" {
				return body
			}
		}
	}
	return ""
}

func fallbackHowto() string {
	return "用一句话说明你要做什么；有参考图、参考视频或商品时一并提供。"
}

func fallbackOutput(title, guide string) string {
	blob := title + " " + guide
	switch {
	case strings.Contains(blob, "分镜"):
		return "可拍摄的分镜表（镜号、景别、画面、时长），必要时附画面提示词。"
	case strings.Contains(blob, "海报"):
		return "可直接生成的海报画面提示词和构图说明。"
	case strings.Contains(blob, "TVC"), strings.Contains(blob, "广告"):
		return "广告脚本或分镜，含时间轴、画面和声音要点。"
	case strings.Contains(blob, "选角"):
		return "候选人说明，以及可全片复用的定妆外形提示词。"
	case strings.Contains(blob, "MV"):
		return "按歌曲结构分段的 MV 分镜，含卡点和记忆点画面。"
	case strings.Contains(blob, "成片"), strings.Contains(blob, "短剧"):
		return "分集或单条成片方案：画面、台词和时长。"
	case strings.Contains(blob, "提示词"), strings.Contains(blob, "画面"):
		return "可直接生成的画面提示词，必要时附负向约束。"
	default:
		return "按技能流程交付的脚本、分镜或画面提示词。"
	}
}

func fallbackScene(title, desc, category string) string {
	if s := strings.TrimSpace(desc); s != "" {
		return s
	}
	if s := SkillSceneByCategory[strings.TrimSpace(category)]; s != "" {
		return s
	}
	if title = strings.TrimSpace(title); title != "" {
		return "需要「" + title + "」这类成片或中间稿时"
	}
	return "短视频创作、分镜或成片"
}

// DeriveSkillFacing 从名称、简介、分类和手册抽出使用场景 / 如何使用 / 输出结果。
func DeriveSkillFacing(title, desc, category, guide string) (scene, howto, output string) {
	guide = strings.TrimSpace(guide)
	scene = firstFacing(
		skillSection(guide, sceneHeadings),
		extractWhenCalled(guide),
		fallbackScene(title, desc, category),
	)
	howto = firstFacing(
		skillSection(guide, howtoHeadings),
		extractHowto(guide),
		fallbackHowto(),
	)
	output = firstFacing(
		skillSection(guide, outputHeadings),
		extractOutput(guide),
		fallbackOutput(title, guide),
	)
	return clipFacing(scene, skillSceneMax), clipFacing(howto, skillHowtoMax), clipFacing(output, skillOutputMax)
}

// FillSkillFacingFromGuide 只补草稿里空着的使用场景 / 如何使用 / 输出结果。
func FillSkillFacingFromGuide(d *SkillDraft, overwrite bool) {
	if d == nil {
		return
	}
	scene, howto, output := DeriveSkillFacing(d.Title, d.Description, d.Category, d.Guide)
	apply := func(cur, next string, max int) string {
		next = clipFacing(next, max)
		if next == "" {
			return cur
		}
		if !overwrite && strings.TrimSpace(cur) != "" {
			return cur
		}
		return next
	}
	d.Scene = apply(d.Scene, scene, skillSceneMax)
	d.Howto = apply(d.Howto, howto, skillHowtoMax)
	d.Output = apply(d.Output, output, skillOutputMax)
}

// SkillFacingUpdates 给空的 scene/howto/output 生成更新字段；无需改动时返回 nil。
func SkillFacingUpdates(s *model.Skill) map[string]any {
	if s == nil {
		return nil
	}
	scene, howto, output := DeriveSkillFacing(s.Title, s.Description, s.Category, s.Guide)
	u := map[string]any{}
	if strings.TrimSpace(s.Scene) == "" && scene != "" {
		u["scene"] = scene
		s.Scene = scene
	}
	if strings.TrimSpace(s.Howto) == "" && howto != "" {
		u["howto"] = howto
		s.Howto = howto
	}
	if strings.TrimSpace(s.Output) == "" && output != "" {
		u["output"] = output
		s.Output = output
	}
	if len(u) == 0 {
		return nil
	}
	return u
}
