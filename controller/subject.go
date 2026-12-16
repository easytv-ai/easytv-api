package controller

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/service"

	"github.com/gin-gonic/gin"
)

// ===== 主体库（API.md 10.2）=====

// GetMySubjects GET /user/subject?kind=&keyword=&page
// 个人空间只列自己 team_id=0 的主体；团队空间列该团队的全部主体（API.md 20）。
func GetMySubjects(c *gin.Context) {
	userId := c.GetInt("id")
	list, total, err := model.GetSubjects(model.SubjectFilter{
		UserId: userId, TeamId: teamIdOf(c),
		Kind: strings.TrimSpace(c.Query("kind")), Keyword: c.Query("keyword"),
		Folder: strings.TrimSpace(c.Query("folder")), Tag: strings.TrimSpace(c.Query("tag")),
		Favorite: c.Query("favorite") == "1", Sort: c.Query("sort"),
	}, parsePageInfo(c))
	if err != nil {
		common.ApiErrorMsg(c, "查询失败")
		return
	}
	pagedResponse(c, list, total)
}

type subjectPayload struct {
	subjectProfileInput
	Kind         *string             `json:"kind"`
	Name         *string             `json:"name"`
	Look         *string             `json:"look"`
	Prompt       *string             `json:"prompt"`
	CoverAssetId *int                `json:"cover_asset_id"`
	Refs         *[]model.SubjectRef `json:"refs"`
	Shared       *int                `json:"shared"`
}

// CreateMySubject POST /user/subject
func CreateMySubject(c *gin.Context) {
	userId := c.GetInt("id")
	var req subjectPayload
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiErrorMsg(c, "无效的参数")
		return
	}
	name := ""
	if req.Name != nil {
		name = trimLimit(*req.Name, 50)
	}
	if name == "" {
		common.ApiErrorMsg(c, "请填写名称")
		return
	}
	kind := model.SubjectKindCharacter
	if req.Kind != nil && model.SubjectKinds[*req.Kind] {
		kind = *req.Kind
	}
	// 团队空间建的主体归团队并对队友共享；个人空间的主体只自己可见（API.md 20）
	s := &model.Subject{UserId: userId, TeamId: teamIdOf(c), Kind: kind, Name: name}
	if s.TeamId > 0 {
		s.Shared = 1
	}
	if req.Look != nil {
		s.Look = trimLimit(*req.Look, 1000)
	}
	if req.Prompt != nil {
		s.Prompt = trimLimit(*req.Prompt, 1000)
	}
	if req.CoverAssetId != nil || req.Refs != nil {
		refs, err := subjectImages(s, req)
		if err != nil {
			common.ApiErrorMsg(c, err.Error())
			return
		}
		s.Refs = subjectRefsJSON(refs)
		if len(refs) > 0 {
			s.CoverAssetId, s.CoverUrl = refs[0].AssetId, refs[0].Url
		}
	}
	if _, err := req.applyProfile(s, kind); err != nil {
		common.ApiErrorMsg(c, err.Error())
		return
	}
	if err := s.Insert(); err != nil {
		respondModelError(c, err, "创建失败")
		return
	}
	s.FillView(userId)
	common.ApiSuccess(c, s)
}

func subjectRefsJSON(refs []model.SubjectRef) string {
	b, _ := json.Marshal(refs)
	return string(b)
}

// 封面始终为第一张参考图。保留用户排序，拒绝无效图片，不能替用户悄悄丢图。
func subjectImages(s *model.Subject, req subjectPayload) ([]model.SubjectRef, error) {
	refs := s.ParseRefs()
	if req.Refs != nil {
		refs = *req.Refs
	}
	var cover int
	if req.CoverAssetId != nil {
		cover = *req.CoverAssetId
	}
	if cover > 0 {
		at := slices.IndexFunc(refs, func(r model.SubjectRef) bool { return r.AssetId == cover })
		if at < 0 {
			refs = append([]model.SubjectRef{{AssetId: cover, Label: "封面"}}, refs...)
		} else if at > 0 {
			first := refs[at]
			copy(refs[1:at+1], refs[:at])
			refs[0] = first
		}
	}
	if len(refs) > model.MaxSubjectRefs {
		return nil, errors.New("参考图最多 6 张")
	}
	ids := make([]int, 0, len(refs))
	for _, r := range refs {
		if r.AssetId <= 0 || slices.Contains(ids, r.AssetId) {
			return nil, errors.New("参考图无效或重复")
		}
		ids = append(ids, r.AssetId)
	}
	assets := model.GetUserAssetsByIds(s.UserId, ids)
	out := make([]model.SubjectRef, 0, len(refs))
	for _, r := range refs {
		asset := assets[r.AssetId]
		if asset == nil || asset.TeamId != s.TeamId || asset.Type != model.AssetTypeImage {
			return nil, errors.New("请选择当前空间内自己拥有的可用图片")
		}
		out = append(out, model.SubjectRef{AssetId: asset.Id, Url: asset.Url, Label: trimLimit(r.Label, 20)})
	}
	return out, nil
}

func currentSubject(c *gin.Context, own bool) *model.Subject {
	userId, teamId := c.GetInt("id"), teamIdOf(c)
	s, err := model.GetUserSubject(userId, teamId, paramInt(c, "id"))
	if err != nil {
		respondModelError(c, err, "查询失败")
		return nil
	}
	if s.TeamId != teamId || (own && s.UserId != userId) {
		respondModelError(c, model.ErrNotFound, "主体不存在")
		return nil
	}
	s.FillView(userId)
	return s
}

// GetMySubject GET /user/subject/:id，画布可直接按 ID 获取主体，不受分页限制。
func GetMySubject(c *gin.Context) {
	if s := currentSubject(c, false); s != nil {
		common.ApiSuccess(c, s)
	}
}

// UpdateMySubject PUT /user/subject/:id
func UpdateMySubject(c *gin.Context) {
	s := currentSubject(c, true)
	if s == nil {
		return
	}
	if len(s.GenerationTaskIds) > 0 {
		common.ApiErrorMsg(c, "参考图任务尚未同步，请稍后再编辑")
		return
	}
	var req subjectPayload
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiErrorMsg(c, "无效的参数")
		return
	}
	fields := map[string]any{}
	if req.Name != nil {
		name := trimLimit(*req.Name, 50)
		if name == "" {
			common.ApiErrorMsg(c, "名称不能为空")
			return
		}
		fields["name"] = name
	}
	if req.Kind != nil && model.SubjectKinds[*req.Kind] {
		fields["kind"] = *req.Kind
	}
	if req.Look != nil {
		fields["look"] = trimLimit(*req.Look, 1000)
	}
	if req.Prompt != nil {
		fields["prompt"] = trimLimit(*req.Prompt, 1000)
	}
	// shared 不可改：主体的团队归属在创建时由空间决定（API.md 20），这里忽略请求里的 shared
	if req.CoverAssetId != nil || req.Refs != nil {
		refs, err := subjectImages(s, req)
		if err != nil {
			common.ApiErrorMsg(c, err.Error())
			return
		}
		fields["refs"] = subjectRefsJSON(refs)
		fields["cover_asset_id"], fields["cover_url"] = 0, ""
		if len(refs) > 0 {
			fields["cover_asset_id"], fields["cover_url"] = refs[0].AssetId, refs[0].Url
		}
	}
	kind := s.Kind
	if next, ok := fields["kind"].(string); ok {
		kind = next
	}
	profile, err := req.applyProfile(s, kind)
	if err != nil {
		common.ApiErrorMsg(c, err.Error())
		return
	}
	for key, val := range profile {
		fields[key] = val
	}
	if len(fields) == 0 {
		common.ApiErrorMsg(c, "没有需要更新的字段")
		return
	}
	if err := s.UpdateFields(fields); err != nil {
		respondModelError(c, err, "保存失败")
		return
	}
	GetMySubject(c)
}

// DeleteMySubject DELETE /user/subject/:id
func DeleteMySubject(c *gin.Context) {
	s := currentSubject(c, true)
	if s == nil {
		return
	}
	if len(s.GenerationTaskIds) > 0 {
		common.ApiErrorMsg(c, "参考图任务尚未同步，请稍后再删除")
		return
	}
	if err := s.DeleteIfIdle(); err != nil {
		common.ApiErrorMsg(c, "删除失败")
		return
	}
	common.ApiSuccess(c, nil)
}

func subjectGenerationResponse(c *gin.Context, tasks []*model.GenerationTask) {
	views := make([]map[string]any, 0, len(tasks))
	for _, t := range tasks {
		views = append(views, taskView(t))
	}
	common.ApiSuccess(c, gin.H{"tasks": views})
}

// QuoteSubjectViews POST /user/subject/:id/quote 只报价，不产生任务。
func QuoteSubjectViews(c *gin.Context) {
	submitSubjectViews(c, false)
}

// GenerateSubjectViews POST /user/subject/:id/generate
func GenerateSubjectViews(c *gin.Context) {
	submitSubjectViews(c, true)
}

func submitSubjectViews(c *gin.Context, submit bool) {
	s := currentSubject(c, true)
	if s == nil {
		return
	}
	var req service.SubjectViewRequest
	if c.Request.ContentLength != 0 && common.DecodeJson(c.Request.Body, &req) != nil {
		common.ApiErrorMsg(c, "无效的参数")
		return
	}
	if !submit {
		quote, err := service.QuoteSubjectViews(s, req)
		if err != nil {
			common.ApiErrorMsg(c, err.Error())
			return
		}
		common.ApiSuccess(c, quote)
		return
	}
	tasks, err := service.GenerateSubjectViews(s, req)
	if err != nil {
		if respondSpaceError(c, err) {
			return
		}
		common.ApiErrorMsg(c, err.Error())
		return
	}
	subjectGenerationResponse(c, tasks)
}

// GetSubjectGeneration GET /user/subject/:id/generation 仅返回本人的最近一批视图。
func GetSubjectGeneration(c *gin.Context) {
	s := currentSubject(c, true)
	if s == nil {
		return
	}
	tasks, err := service.SubjectGenerationTasks(s)
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	subjectGenerationResponse(c, tasks)
}

// SyncMySubjectRefs POST /user/subject/:id/sync
func SyncMySubjectRefs(c *gin.Context) {
	s := currentSubject(c, true)
	if s == nil {
		return
	}
	var req struct {
		TaskIds []int `json:"task_ids"`
	}
	if c.Request.ContentLength != 0 && common.DecodeJson(c.Request.Body, &req) != nil {
		common.ApiErrorMsg(c, "无效的参数")
		return
	}
	if err := service.SyncSubjectRefs(s, req.TaskIds); err != nil {
		common.ApiErrorMsg(c, err.Error())
		return
	}
	s = currentSubject(c, true)
	if s != nil {
		common.ApiSuccess(c, gin.H{"subject": s, "refs": s.RefsView})
	}
}

// CreateSubjectFromAsset POST /user/subject/from-asset { asset_id, kind, name }
func CreateSubjectFromAsset(c *gin.Context) {
	userId := c.GetInt("id")
	var req struct {
		AssetId int    `json:"asset_id"`
		Kind    string `json:"kind"`
		Name    string `json:"name"`
		Look    string `json:"look"`
	}
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiErrorMsg(c, "无效的参数")
		return
	}
	asset, err := model.GetUserAsset(userId, req.AssetId)
	if err != nil || asset.Type != model.AssetTypeImage || asset.TeamId != teamIdOf(c) {
		common.ApiErrorMsg(c, "需要选一张你资产库里的图片")
		return
	}
	name := trimLimit(req.Name, 50)
	if name == "" {
		name = trimLimit(asset.Name, 50)
	}
	kind := model.SubjectKindCharacter
	if model.SubjectKinds[req.Kind] {
		kind = req.Kind
	}
	s := &model.Subject{
		UserId: userId, TeamId: teamIdOf(c), Shared: boolInt(teamIdOf(c) > 0), Kind: kind, Name: name,
		Look: trimLimit(req.Look, 1000), CoverAssetId: asset.Id, CoverUrl: asset.Url,
		Refs: subjectRefsJSON([]model.SubjectRef{{AssetId: asset.Id, Url: asset.Url, Label: "参考"}}),
	}
	if err := s.Insert(); err != nil {
		respondModelError(c, err, "创建失败")
		return
	}
	s.FillView(userId)
	common.ApiSuccess(c, s)
}

// GetSubjectVersions GET /user/subject/:id/versions：自己的或团队共享的主体的版本快照（新的在前，最多 30 条）。
func GetSubjectVersions(c *gin.Context) {
	s := currentSubject(c, false)
	if s == nil {
		return
	}
	list, err := model.GetSubjectVersions(s.Id, 30)
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	common.ApiSuccess(c, gin.H{"version": s.Version, "versions": list})
}

// boolInt true → 1。
func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
