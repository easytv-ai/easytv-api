package service

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"easytv-api/model"
	"easytv-api/setting"
)

// 从 SKILL.md / ZIP 导入技能。
const (
	SkillImportMaxBytes = 50 << 20
)

// SkillDraft 导入得到的预填，还不落库；前端打开编辑器让用户改完再保存。
type SkillDraft struct {
	Title         string                    `json:"title"`
	Description   string                    `json:"description"`
	Category      string                    `json:"category"`
	Guide         string                    `json:"guide"`
	Scene         string                    `json:"scene,omitempty"`
	Howto         string                    `json:"howto,omitempty"`
	Output        string                    `json:"output,omitempty"`
	Example       string                    `json:"example,omitempty"`
	ExampleAssets []model.SkillExampleAsset `json:"example_assets,omitempty"`
	CoverUrl      string                    `json:"cover_url,omitempty"`
	VideoUrl      string                    `json:"video_url,omitempty"`
	CoverAssetId  int                       `json:"cover_asset_id,omitempty"`
	VideoAssetId  int                       `json:"video_asset_id,omitempty"`
}

type skillVisionChatter interface {
	ChatWithImages(modelName, prompt string, images []*model.Asset) (string, error)
}

const skillInferPrompt = `你是短视频技能教练。下面是一份给导演的技能手册（使用者看不到）。
请抽出给使用者看的字段。只输出 JSON，不要解释、不要 Markdown 代码块。
{"description":"一两句说明适用场景、输入和产出","scene":"何时该用这个技能，一两句","howto":"使用者动手前要准备什么，一两句","output":"使用者会得到什么，一两句","example":"用户点试一试时预填的一句话，用用户口吻，可含 [[槽名:默认值]]，不要写成给导演的规则"}
example 必须是用户会说的那一句，不要步骤列表、不要导演规则。槽位只标使用者需要替换的部分。已有字段合理可沿用。`

const skillInferTimeout = 90 * time.Second

// skillNeedsUserFacing 简介 / 准备 / 产出 / 例句任一空，就该从手册里抽。
func skillNeedsUserFacing(d *SkillDraft) bool {
	if d == nil {
		return false
	}
	return strings.TrimSpace(d.Description) == "" || strings.TrimSpace(d.Scene) == "" || strings.TrimSpace(d.Howto) == "" || strings.TrimSpace(d.Output) == "" || strings.TrimSpace(d.Example) == ""
}

func mergeInferredSkillFields(dst *SkillDraft, got SkillDraft, overwrite bool) {
	if dst == nil {
		return
	}
	apply := func(cur, next string, max int) string {
		next = strings.TrimSpace(next)
		if next == "" {
			return cur
		}
		if !overwrite && strings.TrimSpace(cur) != "" {
			return cur
		}
		return clipRunes(next, max)
	}
	dst.Description = apply(dst.Description, got.Description, 500)
	dst.Scene = apply(dst.Scene, got.Scene, 200)
	dst.Howto = apply(dst.Howto, got.Howto, 500)
	dst.Output = apply(dst.Output, got.Output, 500)
	example := apply(dst.Example, got.Example, SkillExampleMaxChars)
	if utf8.RuneCountInString(example) > SkillExampleMaxChars {
		example = string([]rune(example)[:SkillExampleMaxChars])
	}
	dst.Example = example
}

func parseSkillInferJSON(raw string) (SkillDraft, error) {
	raw = strings.TrimSpace(extractJSONObject(raw))
	if raw == "" {
		return SkillDraft{}, errors.New("模型没有返回技能摘要")
	}
	var got SkillDraft
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		return SkillDraft{}, errors.New("模型输出无法解析，请再试一次")
	}
	got.Description = clipRunes(strings.TrimSpace(got.Description), 500)
	got.Scene = clipFacing(strings.TrimSpace(got.Scene), 200)
	got.Howto = clipRunes(strings.TrimSpace(got.Howto), 500)
	got.Output = clipRunes(strings.TrimSpace(got.Output), 500)
	got.Example = strings.TrimSpace(got.Example)
	if utf8.RuneCountInString(got.Example) > SkillExampleMaxChars {
		got.Example = string([]rune(got.Example)[:SkillExampleMaxChars])
	}
	if got.Description == "" && got.Howto == "" && got.Output == "" && got.Example == "" {
		return SkillDraft{}, errors.New("模型没有给出可用的技能摘要")
	}
	return got, nil
}

func skillInferPromptBody(d *SkillDraft) string {
	var b strings.Builder
	b.WriteString(skillInferPrompt)
	b.WriteString("\n\n技能名：")
	b.WriteString(strings.TrimSpace(d.Title))
	if cat := strings.TrimSpace(d.Category); cat != "" {
		b.WriteString("\n分类：")
		b.WriteString(cat)
	}
	if desc := strings.TrimSpace(d.Description); desc != "" {
		b.WriteString("\n已有简介：")
		b.WriteString(desc)
	}
	if scene := strings.TrimSpace(d.Scene); scene != "" {
		b.WriteString("\n已有使用场景：")
		b.WriteString(scene)
	}
	if howto := strings.TrimSpace(d.Howto); howto != "" {
		b.WriteString("\n已有准备：")
		b.WriteString(howto)
	}
	if out := strings.TrimSpace(d.Output); out != "" {
		b.WriteString("\n已有产出：")
		b.WriteString(out)
	}
	if ex := strings.TrimSpace(d.Example); ex != "" {
		b.WriteString("\n已有例句：")
		b.WriteString(ex)
	}
	b.WriteString("\n\n技能手册：\n")
	b.WriteString(strings.TrimSpace(d.Guide))
	return b.String()
}

var skillInferChatFn func(modelName, prompt string) (string, error)

func skillInferChat(modelName, prompt string, meter *TokenMeter) (string, error) {
	if skillInferChatFn != nil {
		return skillInferChatFn(modelName, prompt)
	}
	provider := meter.bind(FindProvider(model.TaskTypeText, modelName))
	chatter, ok := provider.(TextChatter)
	if !ok || provider == nil {
		return "", errors.New("当前网关不支持文本分析")
	}
	return chatter.Chat(modelName, prompt)
}

// FillSkillUserFacing 从技能手册抽出简介、准备、产出、试一试例句。overwrite=false 时只补空字段。
// 成功才扣文本模型积分。手册为空、无需补全、或调用方忽略错误时，草稿原样返回。
func FillSkillUserFacing(ctx context.Context, userId, teamId int, draft *SkillDraft, overwrite bool) error {
	if draft == nil {
		return errors.New("请先填写技能指令")
	}
	if strings.TrimSpace(draft.Guide) == "" {
		return errors.New("请先填写技能指令")
	}
	FillSkillFacingFromGuide(draft, overwrite)
	if !overwrite && !skillNeedsUserFacing(draft) {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, skillInferTimeout)
	defer cancel()

	modelName, payer, points, allowance, err := estimateSkillTextChat(ctx, userId, teamId)
	if err != nil {
		if points > 0 && strings.Contains(err.Error(), "积分不足") {
			return fmt.Errorf("积分不足，生成技能示例需要 %d 积分", points)
		}
		return err
	}
	defer allowance.refund()
	raw, err := runSkillTextChat(ctx, allowance.meter, modelName, skillInferPromptBody(draft))
	if err != nil {
		return err
	}
	got, err := parseSkillInferJSON(raw)
	if err != nil {
		return err
	}
	if err := allowance.charge(userId, payer, &points, "skill-infer-"+model.NewTaskNo(), "生成技能示例 "+modelName); err != nil {
		return err
	}
	mergeInferredSkillFields(draft, got, overwrite)
	allowance.commit()
	Track(userId, "skill_infer", map[string]any{"points": points, "overwrite": overwrite})
	return nil
}

const (
	skillAuthorMessageMax        = 4000
	skillAuthorHistoryMax        = 8
	skillAuthorTurnMax           = 1500
	skillAuthorMarkdownPromptMax = 12000
	skillAuthorReplyMax          = 2000
)

// SkillAuthorTurn 技能教练对话里的一轮（POST /user/skill/author 的 history）。
type SkillAuthorTurn struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// SkillAuthorResult 教练回复；markdown 有值时前端整份替换 SKILL.md。
type SkillAuthorResult struct {
	Reply    string    `json:"reply"`
	Markdown string    `json:"markdown,omitempty"`
	Ask      *AgentAsk `json:"ask,omitempty"`
}

var skillAuthorPrompt = `你是 EasyTV 技能教练。作者通过点选项（也可自己打字）把一个 Skill 聊清楚，再写成 SKILL.md。

SKILL.md 必须是：
---
name: 技能名
description: 一句话给使用者看的简介
scene: 何时用这个技能，一两句
howto: 使用者动手前要准备什么，一两句
output: 使用者会得到什么，一两句
---

正文给导演（工作流 Agent）看，使用者看不到。不要写成「一口气自动跑完」的步骤清单。按下面结构写完整手册，用具体规则，不要空模板：

# 技能名
开篇一两句说清用途，并把最硬的规矩加粗（例如每段必须停下来等确认、角色必须跨镜一致）。

## 什么时候用
- **触发**：什么需求才走它。
- **不触发**：单点修改、只出一张图、只改一句文案这类不要启动它。

## 输入
- 必需 / 可选 / 缺省规格。用户指定时覆盖缺省。

## 锚点与槽位
- **锚点**：固定工艺，不随任务变（链路顺序、确认门、一致性、缺省规格）。
- **槽位**：每次替换的内容（题材、时长、风格、角色、每镜描述）。

## 链路
按段写。多段时每段用三级标题，写清本段产出，并写 **确认门**：本段给用户看什么、未确认前不得进入下一段。单段技能也要写什么时候停下来问。

## 硬约束
编号列出不可违反的规矩，至少包括：未经确认不得跳段；用户指定规格覆盖缺省。

## 测试用例
至少 3 个，每个写「输入」和「预期」。必须有：正常全流程、一条硬约束被遵守、一条不该触发的负例。

只输出 JSON，不要解释、不要 Markdown 代码块：
{"reply":"一两句口语，先说出你的猜测再问","markdown":"完整 SKILL.md；还在提问时留空，写成手册时必须带上，并同时给满意度询问","ask":{"question":"一句话问题","options":["选项A","选项B","选项C"],"more":[{"question":"下一问","options":["…"]}]}}

规则：
- 你只写 SKILL.md 技能手册。不要在画布上搭节点，不要给「创作计划」，不要安排脚本 / 封面 / 视频 / 旁白节点，不要说已经按 9:16 搭好草稿。创建技能不是现在出片。
- 先猜再确认。reply 写成「我猜是…对吗？」或「先定个起点…」，不要命令作者写作文。
- 信息不够就用 ask，markdown 留空。每轮 1～2 问（question + more 最多 1 条）。每问 3～5 个可点选项，写清差别，带「接近，但细节不同」的修正项。可以有一项邀请作者补充（例如「我再补充一些不该触发的情况」）。前端会再加自由输入框，不要再写「其它，请直接输入」。
- 作者刚说「从零聊出一个 Skill / 创建技能」时，先问更接近哪一类，选项必须覆盖：成片类、流程类·环节工具、流程类·流程编排器、单点技法·风格锚定、单点技法·技术参数。每项用一句话说明白。markdown 为空。不要问「这条短视频主要想展示什么」「成品更像教程还是口播」这类正在做片的问题。
- 作者若直接描述想做什么，跳过分类，马上猜方向并确认。即使用户说要做「Skill 介绍短视频」，也只把这类片子的做法写成手册，等作者保存技能后再去对话里调用。
- 接着按需问：链路步骤、何时触发/不该触发、输入、硬约束、默认规格。一次最多 2 问。
- 关键问题答完后立刻输出完整 SKILL.md（YAML 必须含 scene / howto / output；正文必须含什么时候用、输入、链路与确认门、硬约束、测试用例），同时带满意度询问：question 用「你看下这份 Skill 满意吗？」，options 用「满意，就这样」「有地方不是我的意思（我来说）」。
- 流程编排 / 多段成片必须写出确认门，禁止「自动合成到底」。环节工具、风格锚定可以没有三段，但仍要写触发/不触发和测试。
- 作者说满意、忽略满意度询问、或忽略「哪里不对」：一两句确认即可，markdown 必须留空，不要改手册，不要带 ask，不要再出草稿。
- 作者说不满意 / 不是我的意思：markdown 必须留空，不要改手册，不要让作者写作文。ask.question 用「具体是哪里不是你的意思？」，options 必须是这五项：链路环节或顺序不对、每段的产出内容不对、确认门的停顿不对、硬约束不对、默认规格不对。等作者点完其中一项再改手册。
- 作者说「更新我的 Skill」就改现有手册；说「自测我的 Skill」就根据当前手册出试用例，不要从零重写。
- 不要问分类或类型下拉。YAML 不要写 category。
- 要改文件时 markdown 必须是完整文件。
- 保留作者已写好、且这次没要求改的内容。
- scene / howto / output 写给使用者看，放进 YAML；手册正文只给导演，不要再做成表单字段。`

func normalizeSkillAuthorHistory(history []SkillAuthorTurn) []SkillAuthorTurn {
	out := make([]SkillAuthorTurn, 0, skillAuthorHistoryMax)
	for _, turn := range history {
		role := strings.ToLower(strings.TrimSpace(turn.Role))
		if role != "user" && role != "assistant" {
			continue
		}
		content := clipRunes(turn.Content, skillAuthorTurnMax)
		if content == "" {
			continue
		}
		out = append(out, SkillAuthorTurn{Role: role, Content: content})
	}
	if len(out) > skillAuthorHistoryMax {
		out = out[len(out)-skillAuthorHistoryMax:]
	}
	return out
}

func skillAuthorPromptBody(message, markdown string, history []SkillAuthorTurn) string {
	var b strings.Builder
	b.WriteString(skillAuthorPrompt)
	if hist := normalizeSkillAuthorHistory(history); len(hist) > 0 {
		b.WriteString("\n\n此前对话：")
		for _, turn := range hist {
			if turn.Role == "assistant" {
				b.WriteString("\n教练：")
			} else {
				b.WriteString("\n作者：")
			}
			b.WriteString(turn.Content)
		}
	}
	b.WriteString("\n\n当前 SKILL.md：\n")
	md := strings.TrimSpace(markdown)
	if md == "" {
		b.WriteString("（空文件）")
	} else {
		b.WriteString(clipRunes(md, skillAuthorMarkdownPromptMax))
	}
	b.WriteString("\n\n作者本轮：\n")
	b.WriteString(message)
	return b.String()
}

func skillAuthorMarkdownOK(raw string) bool {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "---") {
		return false
	}
	draft, err := ParseSkillMarkdown(s)
	return err == nil && draft.Title != "" && draft.Title != "未命名技能"
}

func stripSkillMarkdownFence(raw string) string {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "```") {
		return s
	}
	s = strings.TrimPrefix(s, "```")
	if i := strings.Index(s, "\n"); i >= 0 {
		lang := strings.ToLower(strings.TrimSpace(s[:i]))
		if lang == "" || lang == "md" || lang == "markdown" || lang == "yaml" || lang == "skill" {
			s = s[i+1:]
		}
	}
	return strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "```"))
}

func parseSkillAuthorJSON(raw string) (SkillAuthorResult, error) {
	raw = strings.TrimSpace(extractJSONObject(raw))
	if raw == "" {
		return SkillAuthorResult{}, errors.New("模型没有返回技能草稿")
	}
	var got SkillAuthorResult
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		return SkillAuthorResult{}, errors.New("模型输出无法解析，请再试一次")
	}
	got.Reply = clipRunes(got.Reply, skillAuthorReplyMax)
	got.Markdown = stripSkillMarkdownFence(got.Markdown)
	if got.Markdown != "" && !skillAuthorMarkdownOK(got.Markdown) {
		got.Markdown = ""
	}
	if got.Markdown != "" {
		got.Markdown = enrichSkillAuthorMarkdown(got.Markdown)
	}
	got.Ask = normalizeSkillAuthorAsk(got.Ask)
	if got.Markdown != "" && got.Ask == nil {
		got.Ask = skillAuthorReviewAsk()
	}
	if got.Reply == "" && got.Markdown != "" {
		got.Reply = "已更新 SKILL.md。"
	}
	if got.Reply == "" && got.Ask != nil {
		got.Reply = got.Ask.Question
	}
	if got.Reply == "" {
		return SkillAuthorResult{}, errors.New("模型没有给出可用的回复")
	}
	return got, nil
}

func normalizeSkillAuthorAsk(ask *AgentAsk) *AgentAsk {
	got := normalizeAgentAsk(ask)
	if got == nil || got.Kind != "" {
		return nil
	}
	return got
}

func estimateSkillTextChat(ctx context.Context, userId, teamId int) (modelName string, payer, points int, allowance textAllowance, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	modelName = distillChatModel()
	if modelName == "" {
		return "", 0, 0, allowance, errors.New("暂无可用的文本模型")
	}
	if err = CanUseTeamPool(userId, teamId); err != nil {
		return "", 0, 0, allowance, err
	}
	payer, err = PayerForTeam(userId, teamId)
	if err != nil {
		return "", 0, 0, allowance, err
	}
	isMember := IsMemberForPricing(userId, teamId)
	points, price, err := EstimateTaskPoints(model.TaskTypeText, modelName, "{}", isMember)
	if err != nil {
		return "", 0, 0, allowance, errors.New("文本模型未定价")
	}
	allowance, err = reserveTextFree(ctx, userId, price, &points)
	if err != nil {
		return "", 0, 0, allowance, err
	}
	if points > 0 && model.GetPointsBalance(nil, payer) < points {
		return modelName, payer, points, allowance, fmt.Errorf("积分不足，需要 %d 积分", points)
	}
	return modelName, payer, points, allowance, nil
}

func runSkillTextChat(ctx context.Context, meter *TokenMeter, modelName, prompt string) (string, error) {
	type chatResult struct {
		raw string
		err error
	}
	done := make(chan chatResult, 1)
	go func() {
		raw, err := skillInferChat(modelName, prompt, meter)
		done <- chatResult{raw, err}
	}()
	select {
	case <-ctx.Done():
		return "", errors.New("生成超时，请稍后重试")
	case r := <-done:
		if r.err != nil {
			return "", fmt.Errorf("分析失败：%v", r.err)
		}
		return r.raw, nil
	}
}

// AuthorSkillMarkdown 技能教练对话：根据作者说明写或改 SKILL.md。成功才扣文本模型积分。
func AuthorSkillMarkdown(ctx context.Context, userId, teamId int, message, markdown string, history []SkillAuthorTurn) (*SkillAuthorResult, error) {
	message = strings.TrimSpace(message)
	if message == "" {
		return nil, errors.New("请先说你想做什么技能")
	}
	if skillAuthorAccepted(message) || skillAuthorIgnored(message) {
		return &SkillAuthorResult{Reply: skillAuthorAcceptedReply}, nil
	}
	history = normalizeSkillAuthorHistory(history)
	message = clipRunes(message, skillAuthorMessageMax)
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, skillInferTimeout)
	defer cancel()

	modelName, payer, points, allowance, err := estimateSkillTextChat(ctx, userId, teamId)
	if err != nil {
		if points > 0 && strings.Contains(err.Error(), "积分不足") {
			return nil, fmt.Errorf("积分不足，编写技能需要 %d 积分", points)
		}
		return nil, err
	}

	defer allowance.refund()
	raw, err := runSkillTextChat(ctx, allowance.meter, modelName, skillAuthorPromptBody(message, markdown, history))
	if err != nil {
		return nil, err
	}
	got, err := parseSkillAuthorJSON(raw)
	if err != nil {
		return nil, err
	}
	applySkillAuthorFixGate(message, &got)
	applySkillAuthorDoneGate(message, &got)
	if err := allowance.charge(userId, payer, &points, "skill-author-"+model.NewTaskNo(), "编写技能 "+modelName); err != nil {
		return nil, err
	}
	allowance.commit()
	Track(userId, "skill_author", map[string]any{"points": points, "wrote": got.Markdown != ""})
	return &got, nil
}

func distillChatModel() string {
	if m := strings.TrimSpace(setting.GetMediaStoryboardModel()); m != "" && FindProvider(model.TaskTypeText, m) != nil {
		return m
	}
	return planModel()
}

func skillCategoryList() string {
	if model.DB == nil {
		return "（未配置）"
	}
	list, err := model.GetActiveCategories(model.CategoryScopeSkill)
	if err != nil || len(list) == 0 {
		return "（未配置）"
	}
	names := make([]string, 0, len(list))
	for _, c := range list {
		if n := strings.TrimSpace(c.Name); n != "" {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return "（未配置）"
	}
	return strings.Join(names, "、")
}

// NormalizeSkillDraftCategory 只保留后台已启用的技能分类，对不上就清空，避免写入无效标签。
func NormalizeSkillDraftCategory(draft *SkillDraft) {
	if draft == nil {
		return
	}
	draft.Category = matchSkillCategory(draft.Category, skillCategoryList())
}

func matchSkillCategory(got, allowed string) string {
	got = strings.TrimSpace(got)
	if got == "" || allowed == "" || allowed == "（未配置）" {
		return ""
	}
	for _, name := range strings.Split(allowed, "、") {
		if strings.EqualFold(strings.TrimSpace(name), got) {
			return strings.TrimSpace(name)
		}
	}
	return ""
}

func parseSkillDraftJSON(raw string) (*SkillDraft, error) {
	raw = strings.TrimSpace(extractJSONObject(raw))
	if raw == "" {
		return nil, errors.New("模型没有返回技能内容，请换几个视频再试")
	}
	var draft SkillDraft
	if err := json.Unmarshal([]byte(raw), &draft); err != nil {
		return nil, errors.New("模型输出无法解析，请再试一次")
	}
	draft.Title = clipRunes(strings.TrimSpace(draft.Title), 80)
	draft.Description = clipRunes(strings.TrimSpace(draft.Description), 500)
	draft.Category = clipRunes(strings.TrimSpace(draft.Category), 50)
	draft.Guide = strings.TrimSpace(draft.Guide)
	if utf8.RuneCountInString(draft.Guide) > SkillGuideMaxChars {
		draft.Guide = clipRunes(draft.Guide, SkillGuideMaxChars)
	}
	draft.Scene = clipFacing(strings.TrimSpace(draft.Scene), 200)
	draft.Howto = clipRunes(strings.TrimSpace(draft.Howto), 500)
	draft.Output = clipRunes(strings.TrimSpace(draft.Output), 500)
	draft.Example = strings.TrimSpace(draft.Example)
	if utf8.RuneCountInString(draft.Example) > SkillExampleMaxChars {
		draft.Example = string([]rune(draft.Example)[:SkillExampleMaxChars])
	}
	if len(draft.ExampleAssets) > SkillExampleAssetMax {
		draft.ExampleAssets = draft.ExampleAssets[:SkillExampleAssetMax]
	}
	if draft.Title == "" || draft.Guide == "" {
		return nil, errors.New("模型没有给出完整的技能，请换几个视频再试")
	}
	return &draft, nil
}

func extractJSONObject(raw string) string {
	i, j := strings.Index(raw, "{"), strings.LastIndex(raw, "}")
	if i < 0 || j <= i {
		return strings.TrimSpace(raw)
	}
	return raw[i : j+1]
}

// ParseSkillPackage 从 Markdown 或包含 SKILL.md 的 ZIP 里抽出技能草稿。
func ParseSkillPackage(filename string, data []byte) (*SkillDraft, error) {
	if len(data) == 0 {
		return nil, errors.New("文件是空的")
	}
	if int64(len(data)) > SkillImportMaxBytes {
		return nil, errors.New("Skill 文件不能超过 50MB")
	}
	name := strings.ToLower(strings.TrimSpace(filename))
	switch {
	case strings.HasSuffix(name, ".md"), strings.HasSuffix(name, ".markdown"):
		return ParseSkillMarkdown(string(data))
	case strings.HasSuffix(name, ".zip"):
		return parseSkillZip(data)
	default:
		return nil, errors.New("请上传 ZIP 或 Markdown（需包含 SKILL.md）")
	}
}

func parseSkillZip(data []byte) (*SkillDraft, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, errors.New("压缩包打不开，请确认是 ZIP")
	}
	var skillFile, fallback *zip.File
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		base := path.Base(strings.ReplaceAll(f.Name, "\\", "/"))
		if strings.HasPrefix(strings.ToLower(f.Name), "__macosx/") {
			continue
		}
		lower := strings.ToLower(base)
		if lower == "skill.md" || lower == "skill.markdown" {
			skillFile = f
			break
		}
		if fallback == nil && (strings.HasSuffix(lower, ".md") || strings.HasSuffix(lower, ".markdown")) {
			fallback = f
		}
	}
	if skillFile == nil {
		skillFile = fallback
	}
	if skillFile == nil {
		return nil, errors.New("压缩包里未找到 SKILL.md")
	}
	rc, err := skillFile.Open()
	if err != nil {
		return nil, errors.New("读取 SKILL.md 失败")
	}
	defer rc.Close()
	body, err := io.ReadAll(io.LimitReader(rc, SkillImportMaxBytes+1))
	if err != nil {
		return nil, errors.New("读取 SKILL.md 失败")
	}
	return ParseSkillMarkdown(string(body))
}

// ParseSkillMarkdown 读 Claude / Cursor 风格的 SKILL.md：YAML 头 + 正文，或首个标题当名称。
func ParseSkillMarkdown(raw string) (*SkillDraft, error) {
	raw = strings.TrimPrefix(raw, "\ufeff")
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("SKILL.md 是空的")
	}
	draft := &SkillDraft{}
	body := raw
	if strings.HasPrefix(raw, "---") {
		rest := strings.TrimPrefix(raw, "---")
		rest = strings.TrimPrefix(rest, "\n")
		end := strings.Index(rest, "\n---")
		if end >= 0 {
			fm := rest[:end]
			body = strings.TrimSpace(rest[end+4:])
			for _, line := range strings.Split(fm, "\n") {
				line = strings.TrimSpace(line)
				i := strings.Index(line, ":")
				if i <= 0 {
					continue
				}
				key := strings.ToLower(strings.TrimSpace(line[:i]))
				val := strings.TrimSpace(line[i+1:])
				val = strings.Trim(val, `"'`)
				switch key {
				case "name", "title":
					if draft.Title == "" {
						draft.Title = val
					}
				case "description":
					draft.Description = val
				case "category":
					draft.Category = val
				case "example":
					draft.Example = val
				case "scene":
					draft.Scene = val
				case "howto":
					draft.Howto = val
				case "output":
					draft.Output = val
				}
			}
		}
	}
	if draft.Title == "" {
		if title, rest, ok := splitMarkdownTitle(body); ok {
			draft.Title = title
			body = rest
		}
	}
	draft.Title = clipRunes(strings.TrimSpace(draft.Title), 80)
	draft.Description = clipRunes(strings.TrimSpace(draft.Description), 500)
	draft.Category = clipRunes(strings.TrimSpace(draft.Category), 50)
	draft.Scene = clipFacing(strings.TrimSpace(draft.Scene), 200)
	draft.Howto = clipRunes(strings.TrimSpace(draft.Howto), 500)
	draft.Output = clipRunes(strings.TrimSpace(draft.Output), 500)
	draft.Example = strings.TrimSpace(draft.Example)
	if utf8.RuneCountInString(draft.Example) > SkillExampleMaxChars {
		return nil, fmt.Errorf("试一试例句不能超过 %d 字符", SkillExampleMaxChars)
	}
	draft.Guide = strings.TrimSpace(body)
	if draft.Title == "" {
		draft.Title = "未命名技能"
	}
	if draft.Guide == "" {
		return nil, errors.New("SKILL.md 没有技能指令")
	}
	if utf8.RuneCountInString(draft.Guide) > SkillGuideMaxChars {
		return nil, fmt.Errorf("技能指令不能超过 %d 字符", SkillGuideMaxChars)
	}
	return draft, nil
}

func enrichSkillAuthorMarkdown(raw string) string {
	draft, err := ParseSkillMarkdown(raw)
	if err != nil || draft == nil {
		return raw
	}
	FillSkillFacingFromGuide(draft, false)
	return composeSkillMarkdown(draft)
}

func composeSkillMarkdown(d *SkillDraft) string {
	if d == nil {
		return ""
	}
	lines := []string{"---", "name: " + skillYAMLScalar(d.Title), "description: " + skillYAMLScalar(d.Description)}
	if strings.TrimSpace(d.Category) != "" {
		lines = append(lines, "category: "+skillYAMLScalar(d.Category))
	}
	if strings.TrimSpace(d.Scene) != "" {
		lines = append(lines, "scene: "+skillYAMLScalar(d.Scene))
	}
	if strings.TrimSpace(d.Howto) != "" {
		lines = append(lines, "howto: "+skillYAMLScalar(d.Howto))
	}
	if strings.TrimSpace(d.Output) != "" {
		lines = append(lines, "output: "+skillYAMLScalar(d.Output))
	}
	if strings.TrimSpace(d.Example) != "" {
		lines = append(lines, "example: "+skillYAMLScalar(d.Example))
	}
	lines = append(lines, "---", "")
	guide := strings.TrimSpace(d.Guide)
	if guide != "" {
		return strings.Join(lines, "\n") + guide + "\n"
	}
	return strings.Join(lines, "\n")
}

func skillYAMLScalar(value string) string {
	v := strings.TrimSpace(value)
	if v == "" {
		return ""
	}
	if strings.ContainsAny(v, ":#\n\"'\\") || strings.TrimSpace(value) != v {
		raw, err := json.Marshal(v)
		if err == nil {
			return string(raw)
		}
	}
	return v
}

func skillAuthorReviewAsk() *AgentAsk {
	return &AgentAsk{
		Question: "你看下这份 Skill 满意吗？",
		Options:  []string{"满意，就这样", "有地方不是我的意思（我来说）"},
	}
}

func skillAuthorFixAsk() *AgentAsk {
	return &AgentAsk{
		Question: "具体是哪里不是你的意思？",
		Options: []string{
			"链路环节或顺序不对",
			"每段的产出内容不对",
			"确认门的停顿不对",
			"硬约束不对",
			"默认规格不对",
		},
	}
}

func skillAuthorWantsFix(message string) bool {
	return strings.Contains(message, "不是我的意思") || strings.Contains(message, "不满意")
}

func applySkillAuthorFixGate(message string, got *SkillAuthorResult) {
	if got == nil || !skillAuthorWantsFix(message) {
		return
	}
	got.Markdown = ""
	got.Ask = skillAuthorFixAsk()
	got.Reply = got.Ask.Question
}

const skillAuthorAcceptedReply = "好，就按这版。要用的话点卡片上的保存或添加到对话。"

func skillAuthorLastLine(message string) string {
	text := strings.TrimSpace(message)
	if i := strings.LastIndex(text, "\n"); i >= 0 {
		return strings.TrimSpace(text[i+1:])
	}
	return text
}

func skillAuthorAccepted(message string) bool {
	text := strings.TrimSpace(message)
	if text == "" || skillAuthorWantsFix(text) {
		return false
	}
	if strings.Contains(text, "满意，就这样") || strings.Contains(text, "滿意，就這樣") {
		return true
	}
	lower := strings.ToLower(text)
	return strings.Contains(lower, "yes, keep it") || strings.EqualFold(strings.TrimSpace(text), "looks good")
}

func skillAuthorIgnored(message string) bool {
	text := strings.TrimSpace(message)
	last := skillAuthorLastLine(text)
	return text == "忽略" || last == "忽略" || strings.EqualFold(text, "ignore") || strings.EqualFold(last, "ignore")
}

func applySkillAuthorDoneGate(message string, got *SkillAuthorResult) {
	if got == nil || (!skillAuthorAccepted(message) && !skillAuthorIgnored(message)) {
		return
	}
	got.Markdown = ""
	got.Ask = nil
	if strings.TrimSpace(got.Reply) == "" {
		got.Reply = skillAuthorAcceptedReply
	}
}

func splitMarkdownTitle(body string) (title, rest string, ok bool) {
	line, remain, _ := strings.Cut(body, "\n")
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "#") {
		return "", body, false
	}
	title = strings.TrimSpace(strings.TrimLeft(line, "#"))
	if title == "" {
		return "", body, false
	}
	return title, strings.TrimSpace(remain), true
}
