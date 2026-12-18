package service

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/setting"

	"gorm.io/gorm"
)

// 从参考视频蒸馏技能、从 SKILL.md / ZIP 导入技能（给前端三种创建入口用）。
const (
	SkillDistillMaxVideos     = 5
	SkillDistillFramesPerClip = 2
	SkillDistillMaxSeconds    = 300
	SkillImportMaxBytes       = 50 << 20
	skillDistillTimeout       = 2 * time.Minute
)

const skillDistillPrompt = `你是短视频技能教练。下面按时间顺序给了若干参考视频的关键帧。
请分析这些片子的题材、镜头语言、节奏、字幕/卖点和成片结构，提炼成一份可复用的 Agent 技能手册。
只输出 JSON，不要解释、不要 Markdown 代码块。字段：
{"title":"不超过20字的技能名","description":"一两句说明适用场景、输入和产出","category":"必须从给定分类里选一个，选不出就留空","guide":"给 Agent 的 Markdown 手册：角色、何时使用、步骤、约束、最终交付"}
分类候选：%s
guide 要具体到别人换一批同类素材也能做出同款。不要提这些参考片的品牌或人名。`

// SkillDraft 蒸馏 / 导入得到的预填，还不落库；前端打开编辑器让用户改完再保存。
type SkillDraft struct {
	Title        string `json:"title"`
	Description  string `json:"description"`
	Category     string `json:"category"`
	Guide        string `json:"guide"`
	CoverUrl     string `json:"cover_url,omitempty"`
	VideoUrl     string `json:"video_url,omitempty"`
	CoverAssetId int    `json:"cover_asset_id,omitempty"`
	VideoAssetId int    `json:"video_asset_id,omitempty"`
}

type skillVisionChatter interface {
	ChatWithImages(modelName, prompt string, images []*model.Asset) (string, error)
}

const skillDistillMaxFrames = SkillDistillMaxVideos * SkillDistillFramesPerClip

// DistillSkillFromVideos 用参考视频写成技能草稿。浏览器已抽帧时传 frameIds，服务端不再跑 ffmpeg。成功才扣文本模型积分。
func DistillSkillFromVideos(ctx context.Context, userId, teamId int, assetIds, frameIds []int) (*SkillDraft, error) {
	if len(assetIds) == 0 {
		return nil, errors.New("请上传至少一个参考视频")
	}
	if len(assetIds) > SkillDistillMaxVideos {
		return nil, fmt.Errorf("最多上传 %d 个参考视频", SkillDistillMaxVideos)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, skillDistillTimeout)
	defer cancel()

	modelName := distillChatModel()
	if modelName == "" {
		return nil, errors.New("暂无可用的文本模型")
	}
	provider := FindProvider(model.TaskTypeText, modelName)
	vision, ok := provider.(skillVisionChatter)
	if !ok || provider == nil {
		return nil, errors.New("当前网关不支持看图分析")
	}
	if err := CanUseTeamPool(userId, teamId); err != nil {
		return nil, err
	}
	payer, err := PayerForTeam(userId, teamId)
	if err != nil {
		return nil, err
	}
	isMember := IsMemberForPricing(userId, teamId)
	points, _, err := EstimateTaskPoints(model.TaskTypeText, modelName, "{}", isMember)
	if err != nil {
		return nil, errors.New("文本模型未定价")
	}
	if points > 0 && model.GetPointsBalance(nil, payer) < points {
		return nil, fmt.Errorf("积分不足，蒸馏技能需要 %d 积分", points)
	}

	videos := make([]*model.Asset, 0, len(assetIds))
	seen := map[int]bool{}
	for _, id := range assetIds {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		src, err := ResolveOwnedAsset(userId, teamId, id)
		if err != nil {
			return nil, err
		}
		if src.TeamId != teamId {
			return nil, errors.New("请先将参考视频引入当前空间")
		}
		if src.Type != model.AssetTypeVideo {
			return nil, fmt.Errorf("「%s」不是视频", src.Name)
		}
		if src.Duration > SkillDistillMaxSeconds+1 {
			return nil, fmt.Errorf("「%s」超过 %d 秒，请裁短后再试", src.Name, SkillDistillMaxSeconds)
		}
		videos = append(videos, src)
	}
	if len(videos) == 0 {
		return nil, errors.New("请上传至少一个参考视频")
	}

	frames, keepCover, err := distillFrames(ctx, userId, teamId, videos, frameIds)
	if err != nil {
		return nil, err
	}
	if len(frames) == 0 {
		return nil, errors.New("这些视频抽不出画面")
	}
	// 外部传入的帧只能借用，不能把可读取等同于本任务有权清理。
	defer func() {
		if len(frameIds) != 0 {
			return
		}
		var temporary []*model.Asset
		for _, a := range frames {
			if keepCover != nil && a.Id == keepCover.Id {
				continue
			}
			temporary = append(temporary, a)
		}
		discardMediaAssets(temporary)
	}()

	cats := skillCategoryList()
	raw, err := vision.ChatWithImages(modelName, fmt.Sprintf(skillDistillPrompt, cats), frames)
	if err != nil {
		return nil, fmt.Errorf("分析失败：%v", err)
	}
	draft, err := parseSkillDraftJSON(raw)
	if err != nil {
		return nil, err
	}
	draft.Category = matchSkillCategory(draft.Category, cats)
	if keepCover != nil {
		draft.CoverUrl = keepCover.Url
		draft.CoverAssetId = keepCover.Id
	}
	draft.VideoUrl = videos[0].Url
	draft.VideoAssetId = videos[0].Id
	if points > 0 {
		bizNo := fmt.Sprintf("skill-distill-%d-%d", userId, common.GetTimestamp())
		if err := model.DB.Transaction(func(tx *gorm.DB) error {
			return model.ConsumePoints(tx, payer, points, model.PointLogSettle, model.PointsBizTask, bizNo, "蒸馏技能 "+modelName, 0)
		}); err != nil {
			common.SysError(fmt.Sprintf("skill distill consume points failed user=%d: %v", userId, err))
		}
	}
	Track(userId, "skill_distill", map[string]any{"videos": len(videos), "frames": len(frames), "points": points})
	return draft, nil
}

func distillFrames(ctx context.Context, userId, teamId int, videos []*model.Asset, frameIds []int) ([]*model.Asset, *model.Asset, error) {
	if len(frameIds) > 0 {
		frames, err := loadDistillFrames(userId, teamId, frameIds)
		if err != nil {
			return nil, nil, err
		}
		var cover *model.Asset
		if len(frames) > 0 {
			cover = frames[0]
		}
		return frames, cover, nil
	}
	return extractDistillFrames(ctx, userId, teamId, videos)
}

func loadDistillFrames(userId, teamId int, frameIds []int) ([]*model.Asset, error) {
	if len(frameIds) > skillDistillMaxFrames {
		return nil, fmt.Errorf("最多提交 %d 张抽帧", skillDistillMaxFrames)
	}
	frames := make([]*model.Asset, 0, len(frameIds))
	seen := map[int]bool{}
	for _, id := range frameIds {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		src, err := ResolveOwnedAsset(userId, teamId, id)
		if err != nil {
			return nil, err
		}
		if src.TeamId != teamId {
			return nil, errors.New("请先将抽帧图片引入当前空间")
		}
		if src.Type != model.AssetTypeImage {
			return nil, fmt.Errorf("「%s」不是抽帧图片", src.Name)
		}
		frames = append(frames, src)
	}
	if len(frames) == 0 {
		return nil, errors.New("这些视频抽不出画面")
	}
	return frames, nil
}

func extractDistillFrames(ctx context.Context, userId, teamId int, videos []*model.Asset) ([]*model.Asset, *model.Asset, error) {
	dir, err := os.MkdirTemp("", "easytv-skill-distill-")
	if err != nil {
		return nil, nil, errors.New("创建临时目录失败")
	}
	defer os.RemoveAll(dir)

	var frames []*model.Asset
	var keepCover *model.Asset
	for _, src := range videos {
		if err := ctx.Err(); err != nil {
			return nil, nil, errors.New("分析超时，请减少视频数量后重试")
		}
		srcPath, err := mediaSourceFile(ctx, dir, src)
		if err != nil {
			return nil, nil, fmt.Errorf("读取「%s」失败：%v", src.Name, err)
		}
		fillAssetMediaInfoFromFile(ctx, src, srcPath)
		if src.Duration > SkillDistillMaxSeconds+1 {
			return nil, nil, fmt.Errorf("「%s」超过 %d 秒，请裁短后再试", src.Name, SkillDistillMaxSeconds)
		}
		products, err := mediaExtractFrames(ctx, dir, src, srcPath, map[string]any{
			"mode": "spread", "count": SkillDistillFramesPerClip,
		})
		if err != nil || len(products) == 0 {
			if err == nil {
				err = errors.New("抽不出画面")
			}
			return nil, nil, fmt.Errorf("「%s」%v", src.Name, err)
		}
		for _, p := range products {
			asset, err := SaveAssetFromFile(p.Path, AssetDraft{
				UserId: userId, TeamId: teamId, Type: model.AssetTypeImage,
				Name: p.Name, Mime: p.Mime, Source: model.AssetSourceMedia,
			})
			if err != nil {
				return nil, nil, fmt.Errorf("保存抽帧失败：%v", err)
			}
			frames = append(frames, asset)
			if keepCover == nil {
				keepCover = asset
			}
		}
	}
	return frames, keepCover, nil
}

func distillChatModel() string {
	if m := strings.TrimSpace(setting.GetMediaStoryboardModel()); m != "" && FindProvider(model.TaskTypeText, m) != nil {
		return m
	}
	return planModel()
}

func skillCategoryList() string {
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
