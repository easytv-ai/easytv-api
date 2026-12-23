package controller

import (
	"encoding/json"

	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/service"

	"github.com/gin-gonic/gin"
)

// ===== 项目（用户侧）=====

// GetMyProjects 项目列表（GET /user/project?keyword=&page=&page_size=）。按请求空间（API.md 20）：
//   - 个人空间：自己 team_id=0 的项目；
//   - 团队空间：team_id=该团队的全部项目（不分作者），行带 owner_id / owner_nickname / canvas_id 与 permission / can_edit / can_delete / can_move。
//
// 兼容：个人空间请求带 scope=team 时按用户所在团队的团队空间列（老前端用法，新前端改用 EasyTV-Team 头）。
func GetMyProjects(c *gin.Context) {
	userId := c.GetInt("id")
	teamId := teamIdOf(c)
	var member *model.TeamMember
	if teamId == 0 && c.Query("scope") == "team" {
		member = service.MembershipOf(userId)
		if member == nil {
			pagedResponse(c, []*model.Project{}, 0)
			return
		}
		teamId = member.TeamId
	}
	var (
		list  []*model.Project
		total int64
		err   error
	)
	if teamId > 0 {
		list, total, err = model.GetTeamProjects(teamId, c.Query("keyword"), parsePageInfo(c))
		if err == nil && member == nil {
			member = service.MembershipOf(userId)
		}
	} else {
		list, total, err = model.GetUserProjects(userId, c.Query("keyword"), parsePageInfo(c))
	}
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	for _, p := range list {
		if p.UserId != userId {
			p.LegacyCanvases = 0
		}
	}
	service.FillProjectAccess(userId, member, list...)
	model.AttachProjectOpenComments(list)
	pagedResponse(c, list, total)
}

// GetMyTrashProjects 回收站（GET /user/project/trash）。
func GetMyTrashProjects(c *gin.Context) {
	userId, teamId := c.GetInt("id"), teamIdOf(c)
	var member *model.TeamMember
	if teamId > 0 {
		member = service.MembershipOf(userId)
		if member == nil || member.TeamId != teamId {
			respondModelError(c, model.ErrNotFound, "团队不存在")
			return
		}
	}
	managed := member != nil && member.EffectivePermission() == model.TeamPermAdmin && c.Query("include_managed") == "true"
	list, total, err := model.ListTrashProjects(userId, teamId, managed, parsePageInfo(c))
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	service.FillProjectAccess(userId, member, list...)
	pagedResponse(c, list, total)
}

// CreateProject 新建项目（POST /user/project）。
func CreateProject(c *gin.Context) {
	var req struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiErrorMsg(c, "无效的参数")
		return
	}
	name := trimLimit(req.Name, 100)
	if name == "" {
		common.ApiErrorMsg(c, "请填写项目名称")
		return
	}
	// 团队空间里新建的项目直接落在团队（API.md 20）
	p := &model.Project{
		UserId:      c.GetInt("id"),
		TeamId:      teamIdOf(c),
		Name:        name,
		Description: trimLimit(req.Description, 500),
	}
	if err := p.Insert(); err != nil {
		respondModelError(c, err, "创建失败")
		return
	}
	service.FillProjectAccess(p.UserId, &model.TeamMember{TeamId: p.TeamId, Permission: teamPermissionOf(c)}, p)
	common.ApiSuccess(c, p)
}

// GetMyProject 项目详情（GET /user/project/:id），附带画布列表。
func GetMyProject(c *gin.Context) {
	userId := c.GetInt("id")
	id := paramInt(c, "id")
	if id == 0 {
		common.ApiErrorMsg(c, "无效的项目 ID")
		return
	}
	p, err := model.GetUserProject(userId, id)
	if err != nil {
		// 团队空间的项目：同团队成员按角色访问（API.md 10.10 / 15 / 20）
		shared, ok := service.CanAccessProject(userId, id)
		if !ok {
			respondModelError(c, err, "查询失败")
			return
		}
		p = shared
		model.AttachProjectOwners([]*model.Project{p})
	}
	var member *model.TeamMember
	if p.TeamId > 0 {
		member = service.MembershipOf(userId)
	}
	service.FillProjectAccess(userId, member, p)
	canvases, err := model.GetProjectCanvases(p.UserId, id)
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	views := make([]map[string]any, 0, len(canvases))
	for _, cv := range canvases {
		views = append(views, cv.View(false))
	}
	if len(canvases) > 0 {
		p.CanvasId = canvases[0].Id
	}
	p.OpenComments = int(model.CountOpenProjectComments(id))
	common.ApiSuccess(c, gin.H{
		"project":  p,
		"canvases": views,
	})
}

// UpdateProject 修改项目（PUT /user/project/:id）。
func UpdateProject(c *gin.Context) {
	userId := c.GetInt("id")
	id := paramInt(c, "id")
	if id == 0 {
		common.ApiErrorMsg(c, "无效的项目 ID")
		return
	}
	var req struct {
		Name        *string `json:"name"`
		Description *string `json:"description"`
		CoverUrl    *string `json:"cover_url"`
	}
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiErrorMsg(c, "无效的参数")
		return
	}
	fields := map[string]any{}
	if req.Name != nil {
		name := trimLimit(*req.Name, 100)
		if name == "" {
			common.ApiErrorMsg(c, "项目名称不能为空")
			return
		}
		fields["name"] = name
	}
	if req.Description != nil {
		fields["description"] = trimLimit(*req.Description, 500)
	}
	if req.CoverUrl != nil {
		fields["cover_url"] = trimLimit(*req.CoverUrl, 500)
	}
	if len(fields) == 0 {
		common.ApiErrorMsg(c, "没有需要更新的字段")
		return
	}
	if err := model.UpdateProjectFields(userId, id, fields); err != nil {
		respondModelError(c, err, "更新失败")
		return
	}
	common.ApiSuccess(c, nil)
}

func PreviewProjectTrash(c *gin.Context) {
	id := paramInt(c, "id")
	owner, ok := projectOwnerForAdmin(c, c.GetInt("id"), id, false)
	if !ok {
		return
	}
	preview, err := model.PreviewProjectTrash(c.Request.Context(), owner, teamIdOf(c), id)
	if err != nil {
		respondModelError(c, err, "获取项目素材统计失败")
		return
	}
	common.ApiSuccess(c, preview)
}

// TrashProject 项目进回收站（DELETE /user/project/:id）。
func TrashProject(c *gin.Context) {
	userId := c.GetInt("id")
	id := paramInt(c, "id")
	if id == 0 {
		common.ApiErrorMsg(c, "无效的项目 ID")
		return
	}
	trashAssets := c.DefaultQuery("trash_assets", "false")
	if trashAssets != "false" && trashAssets != "true" {
		common.ApiErrorMsg(c, "无效的素材回收选项")
		return
	}
	ownerId, ok := projectOwnerForAdmin(c, userId, id, false)
	if !ok {
		return
	}
	graphs, err := model.CanvasGraphsByProject(id, ownerId, false)
	if err != nil {
		respondModelError(c, err, "删除失败")
		return
	}
	if err := model.TrashProjectInSpace(userId, teamIdOf(c), ownerId, id, trashAssets == "true"); err != nil {
		respondModelError(c, err, "删除失败")
		return
	}
	service.ReleaseCanvasGraphs(graphs)
	common.ApiSuccess(c, nil)
}

func PreviewProjectPurge(c *gin.Context) {
	plan, err := model.PreviewProjectPurge(c.Request.Context(), c.GetInt("id"), teamIdOf(c), paramInt(c, "id"))
	if err != nil {
		respondModelError(c, err, "获取项目清理预览失败")
		return
	}
	common.ApiSuccess(c, plan)
}

// 旧版只同意移除记录。提前清理原件还需要独立、明确且无歧义的确认。
func projectPurgeChoices(c *gin.Context) (remove, files, valid bool) {
	query := c.Request.URL.Query()
	for _, key := range []string{"remove_unused", "purge_files"} {
		if v, ok := query[key]; ok && (len(v) != 1 || (v[0] != "true" && v[0] != "false")) {
			return false, false, false
		}
	}
	remove, files = query.Get("remove_unused") == "true", query.Get("purge_files") == "true"
	return remove, files, !files || remove
}

// PurgeProject 在删除事务中复核当前空间、操作人及项目回收批次。
func PurgeProject(c *gin.Context) {
	userId := c.GetInt("id")
	id := paramInt(c, "id")
	if id == 0 {
		common.ApiErrorMsg(c, "无效的项目 ID")
		return
	}
	remove, files, valid := projectPurgeChoices(c)
	if !valid {
		common.ApiErrorMsg(c, "无效的素材移除选项")
		return
	}
	var err error
	if files {
		err = service.PurgeProjectWithFiles(c.Request.Context(), userId, teamIdOf(c), id, c.Query("revision"))
	} else {
		err = model.ConfirmProjectPurge(c.Request.Context(), userId, teamIdOf(c), id, c.Query("revision"), remove)
	}
	if err == model.ErrProjectPurgeChanged {
		common.ApiErrorData(c, err.Error(), gin.H{"reason": "project_purge_changed"})
		return
	}
	if err != nil {
		if plan, other := model.ProjectBlockPlan(err); other == nil {
			common.ApiErrorData(c, plan.Reason, gin.H{"reason": "project_purge_blocked", "reason_code": plan.ReasonCode})
		} else {
			respondModelError(c, err, "永久删除项目失败")
		}
		return
	}
	common.ApiSuccess(c, nil)
}

// RestoreProject 从回收站恢复（POST /user/project/:id/restore）。
func RestoreProject(c *gin.Context) {
	userId := c.GetInt("id")
	id := paramInt(c, "id")
	if id == 0 {
		common.ApiErrorMsg(c, "无效的项目 ID")
		return
	}
	ownerId, ok := projectOwnerForAdmin(c, userId, id, true)
	if !ok {
		return
	}
	var req struct {
		CanvasIDs json.RawMessage `json:"canvas_ids"`
	}
	if c.Request.ContentLength != 0 && common.DecodeJson(c.Request.Body, &req) != nil {
		common.ApiErrorMsg(c, "无效的画布选项")
		return
	}
	restoreWholeProject(c, ownerId, id, req.CanvasIDs)
}

func restoreWholeProject(c *gin.Context, ownerId, id int, ids json.RawMessage) {
	// 旧客户端第一次查询可选画布时只传 choose_independent，尚未确认恢复。
	if ids != nil || c.Request.URL.Query().Has("choose_independent") {
		common.ApiErrorMsg(c, "项目将恢复全部画布，请刷新后重试")
		return
	}
	if ownerId == 0 {
		recovery, err := model.AdminRestoreProjectWithCount(id)
		finishProjectRecovery(c, ownerId, id, recovery, err)
		return
	}
	recovery, err := model.RestoreProjectInSpace(c.GetInt("id"), teamIdOf(c), ownerId, id)
	finishProjectRecovery(c, ownerId, id, recovery, err)
}

func RecoverLegacyCanvases(c *gin.Context) {
	actor, id := c.GetInt("id"), paramInt(c, "id")
	recovery, err := model.RecoverLegacyCanvases(actor, teamIdOf(c), id)
	finishProjectRecovery(c, actor, id, recovery, err)
}

func finishProjectRecovery(c *gin.Context, ownerId, id int, recovery model.ProjectRecovery, err error) {
	if err != nil {
		respondModelError(c, err, "恢复失败")
		return
	}
	if graphs, err := model.CanvasGraphsByProject(id, ownerId, false); err == nil {
		service.RestoreCanvasGraphs(graphs)
	}
	common.ApiSuccess(c, recovery)
}

// projectOwnerForAdmin 删除 / 恢复项目的操作对象：自己的项目返回自己；团队空间里队友的项目要求操作者是该团队所有者或管理员（API.md 15 / 20）。
// trashed 为 true 时在回收站里找。
func projectOwnerForAdmin(c *gin.Context, userId, projectId int, trashed bool) (int, bool) {
	team, permission := teamIdOf(c), teamPermissionOf(c)
	if userId <= 0 || projectId <= 0 || team < 0 || (team > 0 && permission != model.TeamPermAdmin && permission != model.TeamPermEditor) {
		respondModelError(c, model.ErrNotFound, "项目不存在")
		return 0, false
	}
	p := &model.Project{}
	q := model.DB.Where("id = ? AND team_id = ?", projectId, team)
	if trashed {
		q = q.Unscoped().Where("deleted_at IS NOT NULL")
	}
	if err := q.First(p).Error; err != nil || p.UserId <= 0 {
		respondModelError(c, model.ErrNotFound, "项目不存在")
		return 0, false
	}
	if p.UserId == userId {
		return userId, true
	}
	// 只有团队空间的项目才能由团队管理员代删 / 代恢复（API.md 20）
	if p.TeamId <= 0 || permission != model.TeamPermAdmin {
		respondModelError(c, model.ErrNotFound, "项目不存在")
		return 0, false
	}
	return p.UserId, true
}

// MoveProject 项目换空间（POST /user/project/:id/move { team_id }，API.md 20）。只有项目作者能操作：
//   - team_id > 0：移入团队空间，要求作者是该团队成员且权限不是查看者；
//   - team_id = 0：移回个人空间。
//
// 项目里作者的资产（上传到项目的、项目画布上生成的）一起换空间。返回更新后的项目。
func MoveProject(c *gin.Context) { projectMoveRequest(c, false) }

func PreviewProjectMove(c *gin.Context) { projectMoveRequest(c, true) }

func projectMoveRequest(c *gin.Context, preview bool) {
	userId := c.GetInt("id")
	id := paramInt(c, "id")
	if id == 0 {
		common.ApiErrorMsg(c, "无效的项目 ID")
		return
	}
	var req struct {
		TeamId      *int   `json:"team_id"`
		Revision    string `json:"revision"`
		CopyCurrent bool   `json:"copy_current"`
	}
	if err := common.DecodeJson(c.Request.Body, &req); err != nil || req.TeamId == nil || *req.TeamId < 0 || (req.CopyCurrent && (preview || req.Revision == "")) {
		common.ApiErrorMsg(c, "无效的参数")
		return
	}
	p, err := model.GetUserProject(userId, id)
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	member := service.MembershipOf(userId)
	if req.Revision != "" && p.TeamId == *req.TeamId {
		common.ApiErrorData(c, model.ErrProjectMoveChanged.Error(), gin.H{"reason": "project_move_changed"})
		return
	}
	if err := service.CheckProjectMove(p, member, *req.TeamId); err != nil {
		if respondSpaceError(c, err) {
			return
		}
		common.ApiErrorMsg(c, err.Error())
		return
	}
	var plan *model.ProjectMovePlan
	if req.CopyCurrent {
		plan, err = model.CopyCurrentProject(c.Request.Context(), userId, id, *req.TeamId, req.Revision)
	} else {
		plan, err = model.ProjectMove(c.Request.Context(), userId, id, *req.TeamId, req.Revision, preview)
	}
	if err != nil {
		switch err {
		case model.ErrProjectMoveChanged:
			common.ApiErrorData(c, err.Error(), gin.H{"reason": "project_move_changed"})
		case model.ErrProjectMoveBlocked:
			common.ApiErrorData(c, err.Error(), gin.H{"reason": "project_move_blocked"})
		default:
			if !respondSpaceError(c, err) {
				respondModelError(c, err, "项目移动核验失败")
			}
		}
		return
	}
	if preview {
		common.ApiSuccess(c, plan)
		return
	}
	if req.CopyCurrent {
		id = plan.CopiedProjectId
	}
	p, err = model.GetUserProject(userId, id)
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	service.FillProjectAccess(userId, member, p)
	common.ApiSuccess(c, p)
}
