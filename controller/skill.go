package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/service"

	"github.com/gin-gonic/gin"
)

// ===== 技能模板（公开）=====

// GetPublicSkills 已上架官方技能列表（GET /skill?category=&keyword=&page=&page_size=），带登录态时附 favorited。
func GetPublicSkills(c *gin.Context) {
	on := model.SkillStatusOn
	filter := model.SkillFilter{
		Category:      strings.TrimSpace(c.Query("category")),
		Keyword:       strings.TrimSpace(c.Query("keyword")),
		Status:        &on,
		PublicVisible: true, // 官方 + 已上架的用户技能
	}
	switch strings.TrimSpace(c.Query("source")) {
	case "official":
		uid := model.SkillUserOfficial
		filter.UserId = &uid
	case "community":
		uid := model.SkillUserAllPrivate
		filter.UserId = &uid
	}
	list, total, err := model.GetSkills(filter, parsePageInfo(c))
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	model.AttachSkillFavorited(c.GetInt("id"), list)
	pagedResponse(c, list, total)
}

// GetPublicSkill 技能详情（GET /skill/:id），使用次数 +1。
func GetPublicSkill(c *gin.Context) {
	id := paramInt(c, "id")
	if id == 0 {
		common.ApiErrorMsg(c, "无效的 Skill ID")
		return
	}
	s, err := model.GetSkillById(id)
	if err != nil || !s.PublicVisible() {
		common.ApiErrorMsg(c, model.ErrNotFound.Error())
		return
	}
	s.PublicView()
	model.IncreaseSkillUses(id)
	s.Uses++
	if uid := c.GetInt("id"); uid > 0 {
		s.Favorited = model.IsSkillFavorited(uid, id)
	}
	common.ApiSuccess(c, s.WithGraph())
}

// GetMySkill 我的 Skill 详情（GET /user/skill/:id），含画布模板；官方已上架技能也可读。
func GetMySkill(c *gin.Context) {
	id := paramInt(c, "id")
	if id == 0 {
		common.ApiErrorMsg(c, "无效的 Skill ID")
		return
	}
	userId := c.GetInt("id")
	s, err := model.GetSkillById(id)
	if err != nil || (s.UserId == 0 && s.Status != model.SkillStatusOn) {
		common.ApiErrorMsg(c, model.ErrNotFound.Error())
		return
	}
	// 别人的私有技能：只有同团队且已共享才可读（API.md 10.10）
	if s.UserId != 0 && s.UserId != userId {
		if !s.SharedInTeam(model.DB, service.TeamIdOf(userId)) {
			common.ApiErrorMsg(c, model.ErrNotFound.Error())
			return
		}
		s.TeamShared = true
	}
	if err := model.AttachSkillVersions([]*model.Skill{s}, userId); err != nil {
		respondModelError(c, err, "读取技能版本失败")
		return
	}
	s.Favorited = model.IsSkillFavorited(userId, id)
	common.ApiSuccess(c, s.WithGraph())
}

// ===== 用户侧：收藏 / 我的 Skill =====

// ToggleSkillFavorite 收藏 / 取消收藏（POST /user/skill/:id/favorite）。
func ToggleSkillFavorite(c *gin.Context) {
	id := paramInt(c, "id")
	if id == 0 {
		common.ApiErrorMsg(c, "无效的 Skill ID")
		return
	}
	favorited, stars, err := model.ToggleSkillFavorite(c.GetInt("id"), id)
	if err != nil {
		respondModelError(c, err, "操作失败")
		return
	}
	common.ApiSuccess(c, gin.H{"favorited": favorited, "stars": stars})
}

// GetMyFavoriteSkills 我的收藏（GET /user/skill/favorites?category=&keyword=）。
func GetMyFavoriteSkills(c *gin.Context) {
	list, total, err := model.GetFavoriteSkills(c.GetInt("id"),
		strings.TrimSpace(c.Query("category")), strings.TrimSpace(c.Query("keyword")), parsePageInfo(c))
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	pagedResponse(c, list, total)
}

// GetMySkills 我的 Skill（GET /user/skill?category=&keyword=）。
func GetMySkills(c *gin.Context) {
	userId := c.GetInt("id")
	teamId := service.TeamIdOf(userId)
	list, total, err := model.GetSkills(model.SkillFilter{
		Category: strings.TrimSpace(c.Query("category")),
		Keyword:  strings.TrimSpace(c.Query("keyword")),
		UserId:   &userId,
		TeamId:   teamId,
	}, parsePageInfo(c))
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	model.AttachSkillFavorited(userId, list)
	// 标记哪些是团队成员共享过来的，前端据此隐藏编辑与删除
	shared := []*model.Skill{}
	for _, s := range list {
		if s.UserId != userId {
			s.TeamShared = true
			shared = append(shared, s)
		}
	}
	model.AttachSkillAuthors(shared)
	pagedResponse(c, list, total)
}

type userSkillPayload struct {
	SaveAsDraft bool `json:"save_as_draft"`
	// CanvasId 从画布存为 Skill：把该画布的 graph（去敏）作为模板；传 0 表示清除模板
	CanvasId     *int    `json:"canvas_id"`
	Title        *string `json:"title"`
	Description  *string `json:"description"`
	Category     *string `json:"category"`
	CoverUrl     *string `json:"cover_url"`
	VideoUrl     *string `json:"video_url"`
	CoverAssetId int     `json:"cover_asset_id"`
	VideoAssetId int     `json:"video_asset_id"`
	Prompt       *string `json:"prompt"`
	// Guide 技能指令（Markdown）。只注入文本任务。
	Guide        *string `json:"guide"`
	OutputFormat *string `json:"output_format"`
	Scene        *string `json:"scene"`
	Howto        *string `json:"howto"`
	Output       *string `json:"output"`
	Example      *string `json:"example"`
	// ExampleAssets 试一试示例图。省略表示不改；传 [] 清空。
	ExampleAssets json.RawMessage `json:"example_assets"`
	// Shared 共享给团队（API.md 10.10）；用户不在团队时置 true 会报错
	Shared *bool `json:"shared"`
}

// 不重新认领历史地址。编辑未触及的媒体字段时，沿用已有绑定即可。
func sameAssetSelection(id int, url *string, existingId int, existingURL string) bool {
	return (id == 0 || id == existingId) && (url == nil || *url == existingURL)
}

func (p *userSkillPayload) resolveMedia(userId, teamId int, current *model.Skill) error {
	if current != nil {
		if sameAssetSelection(p.CoverAssetId, p.CoverUrl, current.CoverAssetId, current.CoverUrl) {
			p.CoverAssetId = 0
			p.CoverUrl = nil
		}
		if sameAssetSelection(p.VideoAssetId, p.VideoUrl, current.VideoAssetId, current.VideoUrl) {
			p.VideoAssetId = 0
			p.VideoUrl = nil
		}
	}
	var err error
	if p.CoverAssetId != 0 || p.CoverUrl != nil {
		p.CoverUrl, err = service.ResolveAssetMedia(userId, teamId, &p.CoverAssetId, model.AssetTypeImage, p.CoverUrl)
		if err != nil {
			return err
		}
	}
	if p.VideoAssetId != 0 || p.VideoUrl != nil {
		p.VideoUrl, err = service.ResolveAssetMedia(userId, teamId, &p.VideoAssetId, model.AssetTypeVideo, p.VideoUrl)
	}
	return err
}

func (p *userSkillPayload) fields() (map[string]any, string) {
	f := map[string]any{}
	if p.Title != nil {
		title := trimLimit(*p.Title, 100)
		if title == "" {
			return nil, "请填写名称"
		}
		f["title"] = title
	}
	if p.Description != nil {
		f["description"] = trimLimit(*p.Description, 500)
	}
	if p.Category != nil {
		f["category"] = trimLimit(*p.Category, 50)
	}
	if p.CoverUrl != nil {
		f["cover_asset_id"] = p.CoverAssetId
		f["cover_url"] = trimLimit(*p.CoverUrl, 1000)
	}
	if p.VideoUrl != nil {
		f["video_asset_id"] = p.VideoAssetId
		f["video_url"] = trimLimit(*p.VideoUrl, 1000)
	}
	if p.Prompt != nil {
		prompt := strings.TrimSpace(*p.Prompt)
		if len([]rune(prompt)) > service.SkillPromptMaxChars {
			return nil, fmt.Sprintf("提示词模板不能超过 %d 字符", service.SkillPromptMaxChars)
		}
		f["prompt"] = prompt
	}
	if p.Guide != nil {
		guide := strings.TrimSpace(*p.Guide)
		if len([]rune(guide)) > service.SkillGuideMaxChars {
			return nil, fmt.Sprintf("技能指令不能超过 %d 字符", service.SkillGuideMaxChars)
		}
		f["guide"] = guide
	}
	if p.OutputFormat != nil {
		format := strings.TrimSpace(*p.OutputFormat)
		if len([]rune(format)) > service.SkillGuideMaxChars {
			return nil, fmt.Sprintf("输出格式不能超过 %d 字符", service.SkillGuideMaxChars)
		}
		f["output_format"] = format
	}
	if p.Scene != nil {
		f["scene"] = trimLimit(*p.Scene, 200)
	}
	if p.Howto != nil {
		f["howto"] = trimLimit(*p.Howto, 500)
	}
	if p.Output != nil {
		f["output"] = trimLimit(*p.Output, 500)
	}
	return f, ""
}

func (p *userSkillPayload) attachExample(f map[string]any, userId, teamId int) string {
	if p.Example != nil {
		example, msg := service.NormalizeSkillExample(*p.Example)
		if msg != "" {
			return msg
		}
		f["example"] = example
	}
	if p.ExampleAssets != nil {
		raw, err := service.NormalizeSkillExampleAssets(p.ExampleAssets, userId, teamId)
		if err != nil {
			return err.Error()
		}
		f["example_assets"] = raw
	}
	return ""
}

func strField(f map[string]any, k string) string {
	v, _ := f[k].(string)
	return v
}

// applyCanvasTemplate 把用户画布的 graph 写进字段（去掉任务状态与资产 ID）。
func applyCanvasTemplate(userId int, canvasId *int, f map[string]any) string {
	if canvasId == nil {
		return ""
	}
	if *canvasId <= 0 {
		f["graph"] = ""
		f["graph_nodes"] = 0
		return ""
	}
	cv, err := model.GetUserCanvas(userId, *canvasId)
	if err != nil {
		return "画布不存在"
	}
	graph := model.SanitizeSharedGraph(cv.Graph)
	f["graph"] = graph
	f["graph_nodes"] = (&model.Canvas{Graph: graph}).NodeCount()
	return ""
}

// applyTeamShare 处理 shared 开关（API.md 10.10）：置 true 时写入当前团队 id。
func applyTeamShare(userId int, shared *bool, f map[string]any) string {
	if shared == nil {
		return ""
	}
	if !*shared {
		f["shared"] = 0
		return ""
	}
	teamId := service.TeamIdOf(userId)
	if teamId == 0 {
		return "你还不在团队里，无法共享给团队"
	}
	f["team_id"] = teamId
	f["shared"] = 1
	return ""
}

// CreateMySkill 新建私有 Skill（POST /user/skill）。
// 名称必填；技能指令或旧提示词模板至少有一份，否则 Agent 没有可执行的内容。
func CreateMySkill(c *gin.Context) {
	userId := c.GetInt("id")
	var req userSkillPayload
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiErrorMsg(c, "无效的参数")
		return
	}
	if req.Title == nil || strings.TrimSpace(*req.Title) == "" {
		common.ApiErrorMsg(c, "请填写技能名称")
		return
	}
	if err := req.resolveMedia(userId, teamIdOf(c), nil); err != nil {
		common.ApiErrorMsg(c, err.Error())
		return
	}
	f, msg := req.fields()
	if msg != "" {
		common.ApiErrorMsg(c, msg)
		return
	}
	if msg := req.attachExample(f, userId, teamIdOf(c)); msg != "" {
		common.ApiErrorMsg(c, msg)
		return
	}
	if strings.TrimSpace(strField(f, "guide")) == "" && strings.TrimSpace(strField(f, "prompt")) == "" {
		common.ApiErrorMsg(c, "请填写技能指令")
		return
	}
	if msg := applyCanvasTemplate(userId, req.CanvasId, f); msg != "" {
		common.ApiErrorMsg(c, msg)
		return
	}
	if msg := applyTeamShare(userId, req.Shared, f); msg != "" {
		common.ApiErrorMsg(c, msg)
		return
	}
	applyInferredUserFacing(c, f, nil)
	str := func(k string) string { return strField(f, k) }
	nickname := ""
	if u, err := model.GetUserById(userId); err == nil && u != nil {
		nickname = u.Nickname
		if nickname == "" {
			nickname = u.Username
		}
	}
	s := &model.Skill{
		CoverAssetId:  req.CoverAssetId,
		VideoAssetId:  req.VideoAssetId,
		UserId:        userId,
		Title:         str("title"),
		Description:   str("description"),
		AuthorName:    nickname,
		Category:      str("category"),
		CoverUrl:      str("cover_url"),
		VideoUrl:      str("video_url"),
		Prompt:        str("prompt"),
		Guide:         str("guide"),
		OutputFormat:  str("output_format"),
		Scene:         str("scene"),
		Howto:         str("howto"),
		Output:        str("output"),
		Example:       str("example"),
		ExampleAssets: str("example_assets"),
		Status:        model.SkillStatusOn,
		Graph:         str("graph"),
	}
	if v, ok := f["graph_nodes"].(int); ok {
		s.GraphNodes = v
	}
	if v, ok := f["shared"].(int); ok {
		s.Shared = v
	}
	if v, ok := f["team_id"].(int); ok {
		s.TeamId = v
	}
	if err := s.Insert(); err != nil {
		respondModelError(c, err, "创建失败")
		return
	}
	common.ApiSuccess(c, s)
}

// DistillMySkill 从参考视频蒸馏技能草稿（POST /user/skill/distill）。
// 不落库；前端拿到预填后再走 POST /user/skill 保存。
func DistillMySkill(c *gin.Context) {
	var req struct {
		AssetIds []int `json:"asset_ids"`
		FrameIds []int `json:"frame_ids"`
	}
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiErrorMsg(c, "无效的参数")
		return
	}
	userId, teamId := c.GetInt("id"), teamIdOf(c)
	runAI(c, req, func(ctx context.Context) (any, error) {
		return service.DistillSkillFromVideos(ctx, userId, teamId, req.AssetIds, req.FrameIds)
	})
}

// ImportMySkill 从 SKILL.md / ZIP 导入技能草稿（POST /user/skill/import，multipart 字段 file）。
func ImportMySkill(c *gin.Context) {
	limit := int64(service.SkillImportMaxBytes + uploadFormOverhead)
	if c.Request.ContentLength > limit {
		common.ApiErrorMsg(c, "Skill 文件不能超过 50MB")
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, limit)
	file, header, err := c.Request.FormFile("file")
	if err != nil {
		if isBodyTooLarge(err) {
			common.ApiErrorMsg(c, "Skill 文件不能超过 50MB")
			return
		}
		common.ApiErrorMsg(c, "请上传 ZIP 或 Markdown 文件")
		return
	}
	defer file.Close()
	if header.Size > service.SkillImportMaxBytes {
		common.ApiErrorMsg(c, "Skill 文件不能超过 50MB")
		return
	}
	data, err := io.ReadAll(io.LimitReader(file, service.SkillImportMaxBytes+1))
	if err != nil {
		common.ApiErrorMsg(c, "读取文件失败")
		return
	}
	draft, err := service.ParseSkillPackage(header.Filename, data)
	if err != nil {
		common.ApiErrorMsg(c, err.Error())
		return
	}
	service.NormalizeSkillDraftCategory(draft)
	if err := service.FillSkillUserFacing(c.Request.Context(), c.GetInt("id"), teamIdOf(c), draft, false); err != nil {
		common.SysError("skill import infer: " + err.Error())
	}
	common.ApiSuccess(c, draft)
}

func skillDraftFromFields(f map[string]any, cur *model.Skill) *service.SkillDraft {
	d := &service.SkillDraft{}
	if cur != nil {
		d.Title, d.Description, d.Category = cur.Title, cur.Description, cur.Category
		d.Guide, d.Howto, d.Output, d.Example = cur.Guide, cur.Howto, cur.Output, cur.Example
	}
	overlay := func(k string, dst *string) {
		if v, ok := f[k].(string); ok {
			*dst = v
		}
	}
	overlay("title", &d.Title)
	overlay("description", &d.Description)
	overlay("category", &d.Category)
	overlay("guide", &d.Guide)
	overlay("howto", &d.Howto)
	overlay("output", &d.Output)
	overlay("example", &d.Example)
	return d
}

func writeInferredUserFacing(f map[string]any, cur *model.Skill, d *service.SkillDraft) {
	if d == nil {
		return
	}
	curDesc, curHowto, curOut, curEx := "", "", "", ""
	if cur != nil {
		curDesc, curHowto, curOut, curEx = cur.Description, cur.Howto, cur.Output, cur.Example
	}
	setIfEmpty := func(key, got, current string) {
		if strings.TrimSpace(got) == "" {
			return
		}
		if v, ok := f[key].(string); ok && strings.TrimSpace(v) != "" {
			return
		}
		if _, ok := f[key]; !ok && strings.TrimSpace(current) != "" {
			return
		}
		f[key] = got
	}
	setIfEmpty("description", d.Description, curDesc)
	setIfEmpty("howto", d.Howto, curHowto)
	setIfEmpty("output", d.Output, curOut)
	setIfEmpty("example", d.Example, curEx)
}

func applyInferredUserFacing(c *gin.Context, f map[string]any, current *model.Skill) {
	draft := skillDraftFromFields(f, current)
	if err := service.FillSkillUserFacing(c.Request.Context(), c.GetInt("id"), teamIdOf(c), draft, false); err != nil {
		common.SysError("skill save infer: " + err.Error())
		return
	}
	writeInferredUserFacing(f, current, draft)
}

// InferMySkill 从技能指令抽出简介 / 准备 / 产出 / 试一试例句（POST /user/skill/infer）。
func InferMySkill(c *gin.Context) {
	var req struct {
		Title       string `json:"title"`
		Description string `json:"description"`
		Category    string `json:"category"`
		Guide       string `json:"guide"`
		Howto       string `json:"howto"`
		Output      string `json:"output"`
		Example     string `json:"example"`
		Overwrite   *bool  `json:"overwrite"`
	}
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiErrorMsg(c, "无效的参数")
		return
	}
	overwrite := true
	if req.Overwrite != nil {
		overwrite = *req.Overwrite
	}
	userId, teamId := c.GetInt("id"), teamIdOf(c)
	draft := &service.SkillDraft{
		Title: req.Title, Description: req.Description, Category: req.Category,
		Guide: req.Guide, Howto: req.Howto, Output: req.Output, Example: req.Example,
	}
	runAI(c, req, func(ctx context.Context) (any, error) {
		if err := service.FillSkillUserFacing(ctx, userId, teamId, draft, overwrite); err != nil {
			return nil, err
		}
		return draft, nil
	})
}

// AuthorMySkill 技能教练对话：写或改 SKILL.md（POST /user/skill/author）。
func AuthorMySkill(c *gin.Context) {
	var req struct {
		Message  string                    `json:"message"`
		Markdown string                    `json:"markdown"`
		History  []service.SkillAuthorTurn `json:"history"`
	}
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiErrorMsg(c, "无效的参数")
		return
	}
	userId, teamId := c.GetInt("id"), teamIdOf(c)
	runAI(c, req, func(ctx context.Context) (any, error) {
		return service.AuthorSkillMarkdown(ctx, userId, teamId, req.Message, req.Markdown, req.History)
	})
}

func editableSkill(c *gin.Context, id int, saveAsDraft bool) *model.Skill {
	s, err := model.GetUserSkill(c.GetInt("id"), id)
	if err != nil {
		respondModelError(c, err, "查询失败")
		return nil
	}
	if !s.Editable() && !saveAsDraft {
		common.ApiErrorMsg(c, "请先撤回审核或下架技能，再编辑或删除")
		return nil
	}
	if err := model.AttachSkillVersions([]*model.Skill{s}, s.UserId); err != nil {
		respondModelError(c, err, "读取技能版本失败")
		return nil
	}
	return s
}

// UpdateMySkill 修改私有 Skill（PUT /user/skill/:id）。
func UpdateMySkill(c *gin.Context) {
	id := paramInt(c, "id")
	if id == 0 {
		common.ApiErrorMsg(c, "无效的 Skill ID")
		return
	}
	var req userSkillPayload
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiErrorMsg(c, "无效的参数")
		return
	}
	s := editableSkill(c, id, req.SaveAsDraft)
	if s == nil {
		return
	}
	if err := req.resolveMedia(c.GetInt("id"), teamIdOf(c), s); err != nil {
		common.ApiErrorMsg(c, err.Error())
		return
	}
	f, msg := req.fields()
	if msg != "" {
		common.ApiErrorMsg(c, msg)
		return
	}
	if msg := req.attachExample(f, c.GetInt("id"), teamIdOf(c)); msg != "" {
		common.ApiErrorMsg(c, msg)
		return
	}
	if msg := applyCanvasTemplate(c.GetInt("id"), req.CanvasId, f); msg != "" {
		common.ApiErrorMsg(c, msg)
		return
	}
	if msg := applyTeamShare(c.GetInt("id"), req.Shared, f); msg != "" {
		common.ApiErrorMsg(c, msg)
		return
	}
	applyInferredUserFacing(c, f, s)
	if len(f) == 0 {
		common.ApiErrorMsg(c, "没有需要更新的字段")
		return
	}
	if err := model.SaveSkillDraft(s, f); err != nil {
		respondSkillTransitionError(c, err)
		return
	}
	common.ApiSuccess(c, nil)
}

// DeleteMySkill 删除私有 Skill（DELETE /user/skill/:id）。
func DeleteMySkill(c *gin.Context) {
	id := paramInt(c, "id")
	if id == 0 {
		common.ApiErrorMsg(c, "无效的 Skill ID")
		return
	}
	if editableSkill(c, id, false) == nil {
		return
	}
	if err := model.DeleteUserSkill(c.GetInt("id"), id); err != nil {
		respondModelError(c, err, "删除失败")
		return
	}
	common.ApiSuccess(c, nil)
}
