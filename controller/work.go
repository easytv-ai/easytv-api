package controller

import (
	"fmt"
	"strconv"
	"strings"

	"easytv-api/common"
	"easytv-api/constant"
	"easytv-api/model"
	"easytv-api/service"

	"github.com/gin-gonic/gin"
)

// ===== 作品 =====

// GetPublicWorks 公开信息流（GET /work?keyword=）。
func GetPublicWorks(c *gin.Context) {
	published := model.WorkStatusPublished
	filter := model.WorkFilter{
		Status:   &published,
		Keyword:  strings.TrimSpace(c.Query("keyword")),
		Category: strings.TrimSpace(c.Query("category")),
		UserId:   queryInt(c, "user_id", 0),
		Lang:     service.NormalizeWorkLang(c.Query("lang")),
	}
	if c.Query("featured") == "1" {
		featured := 1
		filter.Featured = &featured
	}
	feed := c.Query("feed")
	if (feed == "home" || feed == "explore") && filter.Keyword == "" && filter.UserId == 0 && filter.Featured == nil {
		version, _ := strconv.ParseInt(c.Query("version"), 10, 64)
		list, total, snapshot, err := model.RecommendedWorks(filter, feed == "home", version, parsePageInfo(c))
		if err != nil {
			respondModelError(c, err, "查询推荐失败")
			return
		}
		model.AttachLiked(c.GetInt("id"), list)
		common.ApiSuccess(c, gin.H{"items": list, "total": total, "version": snapshot})
		return
	}
	list, total, err := model.GetWorks(filter, parsePageInfo(c))
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	model.AttachLiked(c.GetInt("id"), list)
	pagedResponse(c, list, total)
}

// ToggleWorkLike 点赞 / 取消点赞（POST /user/work/:id/like），返回 { liked, like_count }。
func ToggleWorkLike(c *gin.Context) {
	id := paramInt(c, "id")
	if id == 0 {
		common.ApiErrorMsg(c, "无效的作品 ID")
		return
	}
	liked, count, err := model.ToggleWorkLike(c.GetInt("id"), id)
	if err != nil {
		respondModelError(c, err, "操作失败")
		return
	}
	if liked {
		notifyWorkLiked(c.GetInt("id"), id, count)
	}
	common.ApiSuccess(c, gin.H{"liked": liked, "like_count": count})
}

// notifyWorkLiked 作品收到喜欢时通知作者：每部作品 24 小时内只发一条，自己点赞不通知。
func notifyWorkLiked(likerId, workId, count int) {
	w, err := model.GetWorkById(workId)
	if err != nil || w.UserId == likerId {
		return
	}
	link := fmt.Sprintf("/watch/%d", workId)
	if model.HasRecentNotification(w.UserId, model.NotificationTypeLike, link, common.GetTimestamp()-86400) {
		return
	}
	names := model.GetUserNicknames([]int{likerId})
	who := names[likerId]
	if who == "" {
		who = "有人"
	}
	content := fmt.Sprintf("《%s》收到了新的喜欢，目前共 %d 个。", w.Title, count)
	model.PushNotification(w.UserId, model.NotificationTypeLike, who+" 喜欢了你的作品", content, link)
}

// GetAuthorProfile 作者主页（GET /author/:id，匿名）：昵称、加入时间与作品统计。
func GetAuthorProfile(c *gin.Context) {
	id := paramInt(c, "id")
	if id == 0 {
		common.ApiErrorMsg(c, "无效的用户 ID")
		return
	}
	u, err := model.GetUserById(id)
	if err != nil || u == nil || u.Status != constant.UserStatusEnabled {
		common.ApiErrorMsg(c, "作者不存在")
		return
	}
	stats := model.GetAuthorStats(id)
	nickname := u.Nickname
	if nickname == "" {
		nickname = u.Username
	}
	viewer := c.GetInt("id")
	common.ApiSuccess(c, gin.H{
		"id":              u.Id,
		"nickname":        nickname,
		"avatar":          model.SettingAvatar(u.Setting),
		"joined_at":       u.CreatedAt,
		"work_count":      stats.WorkCount,
		"like_total":      stats.LikeTotal,
		"view_total":      stats.ViewTotal,
		"mine":            viewer == u.Id,
		"followers":       model.CountFollowers(u.Id),
		"following_count": model.CountFollowing(u.Id),
		"is_following":    model.IsFollowing(viewer, u.Id),
	})
}

// GetPublicWork 公开详情（GET /work/:id），浏览数 +1。
func GetPublicWork(c *gin.Context) {
	id := paramInt(c, "id")
	if id == 0 {
		common.ApiErrorMsg(c, "无效的作品 ID")
		return
	}
	w, err := model.GetPublishedWork(id)
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	model.IncreaseWorkView(id)
	w.ViewCount++
	model.AttachLiked(c.GetInt("id"), []*model.Work{w})
	w.AttachSource()
	common.ApiSuccess(c, w)
}

// 旧客户端单传开源表示同时公开过程；显式关闭制作过程也要关闭做同款。
// nil 在编辑时表示未改动，创建时默认不公开。
func normalizeWorkSharing(show *bool, open *int) (*bool, *int, string) {
	if open != nil && *open == 1 {
		if show != nil && !*show {
			return nil, nil, "开放做同款需要同时公开制作过程"
		}
		enabled := true
		show = &enabled
	}
	if show != nil && !*show && open == nil {
		disabled := 0
		open = &disabled
	}
	return show, open, ""
}

// 做同款来源校验：来源画布必须属于发布者，技能必须已公开或属于作者。
func validateWorkSource(userId, sourceCanvasId, sourceSkillId, openSource int) string {
	if openSource != 0 && openSource != 1 {
		return "open_source 只能是 0 或 1"
	}
	if sourceCanvasId < 0 || sourceSkillId < 0 {
		return "无效的来源"
	}
	if sourceCanvasId > 0 {
		if _, err := model.GetUserCanvas(userId, sourceCanvasId); err != nil {
			return "来源画布不存在或不属于你"
		}
	}
	if sourceSkillId > 0 {
		s, err := model.GetSkillById(sourceSkillId)
		if err != nil || (!s.PublicVisible() && s.UserId != userId) {
			return "Skill 不存在"
		}
	}
	if openSource == 1 && sourceCanvasId == 0 {
		return "开源作品需要指定来源画布"
	}
	return ""
}

// CloneWork 做同款（POST /user/work/:id/clone）：把开源作品的来源画布去敏后复制到我的新项目，返回 { canvas_id, project_id }。
func CloneWork(c *gin.Context) {
	userId := c.GetInt("id")
	id := paramInt(c, "id")
	if id == 0 {
		common.ApiErrorMsg(c, "无效的作品 ID")
		return
	}
	w, err := model.GetPublishedWork(id)
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	if !w.CanClone() {
		common.ApiErrorMsg(c, "作者未开放做同款")
		return
	}
	src, err := w.CloneSource()
	if err != nil {
		common.ApiErrorMsg(c, "来源画布已不可用")
		return
	}
	name := w.Title
	if name == "" {
		name = src.Name
	}
	cv, err := model.CopyCanvasToUser(userId, src, "同款 · "+name, fmt.Sprintf("做同款：来自作品 #%d", w.Id), w.Id)
	if err != nil {
		respondModelError(c, err, "复制失败")
		return
	}
	model.IncreaseWorkClone(w.Id)
	service.RewardWorkClone(w.UserId, userId, w.Id, w.Title)
	service.Track(userId, model.TrackEventWorkClone, map[string]any{
		"work_id": w.Id, "author_id": w.UserId, "source_canvas_id": w.SourceCanvasId, "skill_id": w.SourceSkillId, "canvas_id": cv.Id,
	})
	common.ApiSuccess(c, gin.H{"canvas_id": cv.Id, "project_id": cv.ProjectId})
}

// GetWorkClonePreview GET /work/:id/clone-preview：做同款前的预览（开源作品；登录时按会员价估算）。
func GetWorkClonePreview(c *gin.Context) {
	w, err := model.GetPublishedWork(paramInt(c, "id"))
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	if !w.CanClone() {
		common.ApiErrorMsg(c, "作者未开放做同款")
		return
	}
	src, err := w.CloneSource()
	if err != nil {
		common.ApiErrorMsg(c, "来源画布已不可用")
		return
	}
	common.ApiSuccess(c, service.BuildClonePreview(w, src, c.GetInt("id")))
}

// GetMyWorks 我的作品（GET /user/work?status=&keyword=）。
func GetMyWorks(c *gin.Context) {
	filter := model.WorkFilter{
		UserId:  c.GetInt("id"),
		Keyword: strings.TrimSpace(c.Query("keyword")),
	}
	if raw := strings.TrimSpace(c.Query("status")); raw != "" {
		status := queryInt(c, "status", 0)
		if !model.IsValidWorkStatus(status) {
			common.ApiErrorMsg(c, "无效的状态")
			return
		}
		filter.Status = &status
	}
	list, total, err := model.GetWorks(filter, parsePageInfo(c))
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	if err := model.AttachWorkGrowth(list); err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	pagedResponse(c, list, total)
}

// GetMyLikedWorks 我赞过的作品（GET /user/work/likes），只含仍在发布中的。
func GetMyLikedWorks(c *gin.Context) {
	list, total, err := model.GetLikedWorks(c.GetInt("id"), parsePageInfo(c))
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	pagedResponse(c, list, total)
}

// CreateWork 从资产发布作品（POST /user/work）。
func CreateWork(c *gin.Context) {
	userId := c.GetInt("id")
	var req struct {
		Title        string  `json:"title"`
		Description  string  `json:"description"`
		AssetId      int     `json:"asset_id"`
		ProjectId    int     `json:"project_id"`
		CoverUrl     *string `json:"cover_url"`
		CoverAssetId int     `json:"cover_asset_id"`
		Category     string  `json:"category"`
		CanvasId     int     `json:"canvas_id"`
		ShowProcess  *bool   `json:"show_process"`
		// 做同款
		SourceCanvasId int  `json:"source_canvas_id"`
		SourceSkillId  int  `json:"source_skill_id"`
		OpenSource     *int `json:"open_source"`
		// Lang 投放地区：发布弹窗选择，默认当前界面对应地区
		Lang string `json:"lang"`
	}
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiErrorMsg(c, "无效的参数")
		return
	}
	title := trimLimit(req.Title, 200)
	if title == "" {
		common.ApiErrorMsg(c, "请填写作品标题")
		return
	}
	if req.AssetId <= 0 {
		common.ApiErrorMsg(c, "请选择成片资产")
		return
	}
	asset, err := model.GetUserAsset(userId, req.AssetId)
	if err != nil {
		respondModelError(c, err, "查询资产失败")
		return
	}
	if asset.TeamId != teamIdOf(c) {
		common.ApiErrorMsg(c, "请在视频所属空间发布作品")
		return
	}
	if asset.Type != model.AssetTypeVideo {
		common.ApiErrorMsg(c, "只能发布视频资产")
		return
	}
	if req.ProjectId > 0 {
		if _, err := model.GetUserProject(userId, req.ProjectId); err != nil {
			respondModelError(c, err, "查询项目失败")
			return
		}
	}
	if req.CanvasId > 0 {
		cv, err := model.GetUserCanvas(userId, req.CanvasId)
		if err != nil {
			respondModelError(c, err, "查询画布失败")
			return
		}
		if req.ProjectId == 0 {
			req.ProjectId = cv.ProjectId
		}
	}
	show, _, msg := normalizeWorkSharing(req.ShowProcess, req.OpenSource)
	if msg != "" {
		common.ApiErrorMsg(c, msg)
		return
	}
	openSource := 0
	if req.OpenSource != nil {
		openSource = *req.OpenSource
	}
	if openSource == 1 && req.SourceCanvasId == 0 {
		// 开源但没单独指定来源画布：默认用制作过程所在画布
		req.SourceCanvasId = req.CanvasId
	}
	if msg := validateWorkSource(userId, req.SourceCanvasId, req.SourceSkillId, openSource); msg != "" {
		common.ApiErrorMsg(c, msg)
		return
	}
	cover, err := service.ResolveAssetMedia(userId, teamIdOf(c), &req.CoverAssetId, model.AssetTypeImage, req.CoverUrl)
	if err != nil {
		common.ApiErrorMsg(c, err.Error())
		return
	}
	coverUrl := ""
	if cover != nil {
		coverUrl = trimLimit(*cover, 1000)
	}
	if coverUrl == "" {
		// 没选封面就用视频抽帧（OSS 截帧约 1 秒，抽不到留空由前端用视频首帧）
		coverUrl = service.EnsureAssetCover(asset)
	}
	w := &model.Work{
		CoverAssetId: req.CoverAssetId,
		UserId:       userId,
		ProjectId:    req.ProjectId,
		AssetId:      asset.Id,
		Title:        title,
		Description:  trimLimit(req.Description, 1000),
		CoverUrl:     coverUrl,
		Category:     trimLimit(req.Category, 50),
		CanvasId:     req.CanvasId,
		ShowProcess:  show != nil && *show,
		VideoUrl:     asset.Url,
		Duration:     asset.Duration,
		Status:       model.WorkStatusPendingReview,

		SourceCanvasId: req.SourceCanvasId,
		SourceSkillId:  req.SourceSkillId,
		OpenSource:     openSource,
		Lang:           service.NormalizeWorkLang(req.Lang),
	}
	job, err := service.PreparePlayback(asset)
	if err != nil {
		common.ApiErrorMsg(c, err.Error())
		return
	}
	if err := publishWorkWithPlayback(w, nil, true, job); err != nil {
		respondModelError(c, err, "发布失败")
		return
	}
	common.ApiSuccess(c, w)
}

func NotifyWorkPublished(w *model.Work) {
	model.ScheduleNewWork()
	service.TrackOnce(w.UserId, model.TrackEventFirstWork, map[string]any{"work_id": w.Id})
	// 关注的作者发新作品：给粉丝发站内信
	go NotifyFollowersNewWork(w, authorDisplayName(w.UserId))
}

func RetryWorkPlayback(c *gin.Context) {
	userId := c.GetInt("id")
	w, err := model.GetUserWork(userId, paramInt(c, "id"))
	if err != nil {
		respondModelError(c, err, "查询作品失败")
		return
	}
	if w.Status != model.WorkStatusDraft || w.PlaybackStatus != model.PlaybackFailed || w.PlaybackKey == "" {
		common.ApiErrorMsg(c, "只能重试转码失败且未撤回的作品")
		return
	}
	a, err := model.GetUserAsset(userId, w.AssetId)
	if err != nil || a.TeamId != teamIdOf(c) {
		common.ApiErrorMsg(c, "请在原视频所属空间重试")
		return
	}
	job, err := service.PreparePlayback(a)
	if err != nil || job == nil || !job.MatchesPlaybackKey(w.PlaybackKey) {
		common.ApiErrorMsg(c, "转码暂不可用或原视频已变更")
		return
	}
	if err := model.RetryPlayback(w); err != nil {
		respondModelError(c, err, "无法重试，请刷新作品列表")
		return
	}
	common.ApiSuccess(c, w)
}

// authorDisplayName 昵称优先，回退账号名。
func authorDisplayName(userId int) string {
	if names := model.GetUserNicknames([]int{userId}); names[userId] != "" {
		return names[userId]
	}
	return "你关注的作者"
}

// UpdateMyWork 修改作品 / 上下架（PUT /user/work/:id）。
func UpdateMyWork(c *gin.Context) {
	userId := c.GetInt("id")
	id := paramInt(c, "id")
	if id == 0 {
		common.ApiErrorMsg(c, "无效的作品 ID")
		return
	}
	var req struct {
		Title           *string `json:"title"`
		Description     *string `json:"description"`
		CoverUrl        *string `json:"cover_url"`
		CoverAssetId    int     `json:"cover_asset_id"`
		Category        *string `json:"category"`
		Status          *int    `json:"status"`
		ShowProcess     *bool   `json:"show_process"`
		RefreshSnapshot bool    `json:"refresh_snapshot"`
		AssetId         *int    `json:"asset_id"`
		VideoUrl        *string `json:"video_url"`
		// 做同款
		SourceCanvasId *int `json:"source_canvas_id"`
		SourceSkillId  *int `json:"source_skill_id"`
		OpenSource     *int `json:"open_source"`
		// Lang 投放地区
		Lang *string `json:"lang"`
	}
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiErrorMsg(c, "无效的参数")
		return
	}
	w, err := model.GetUserWork(userId, id)
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	if !w.MatchesPlaybackSource(req.AssetId, req.VideoUrl) {
		common.ApiErrorMsg(c, "已发布作品不能直接替换成片，请另发作品")
		return
	}
	var msg string
	req.ShowProcess, req.OpenSource, msg = normalizeWorkSharing(req.ShowProcess, req.OpenSource)
	if msg != "" {
		common.ApiErrorMsg(c, msg)
		return
	}
	fields := map[string]any{}
	if req.SourceCanvasId != nil || req.SourceSkillId != nil || req.OpenSource != nil {
		sourceCanvasId, sourceSkillId, openSource := w.SourceCanvasId, w.SourceSkillId, w.OpenSource
		if req.SourceCanvasId != nil {
			sourceCanvasId = *req.SourceCanvasId
			fields["source_canvas_id"] = sourceCanvasId
		}
		if req.SourceSkillId != nil {
			sourceSkillId = *req.SourceSkillId
			fields["source_skill_id"] = sourceSkillId
		}
		if req.OpenSource != nil {
			openSource = *req.OpenSource
			fields["open_source"] = openSource
		}
		if openSource == 1 && sourceCanvasId == 0 && w.CanvasId > 0 {
			sourceCanvasId = w.CanvasId
			fields["source_canvas_id"] = sourceCanvasId
		}
		// 旧工程的源画布已消失时仍允许撤销公开。
		if openSource != 0 && w.OpenSource != 1 || sourceCanvasId != w.SourceCanvasId || sourceSkillId != w.SourceSkillId || (openSource != 0 && openSource != 1) {
			if msg := validateWorkSource(userId, sourceCanvasId, sourceSkillId, openSource); msg != "" {
				common.ApiErrorMsg(c, msg)
				return
			}
		}
	}
	if req.Title != nil {
		title := trimLimit(*req.Title, 200)
		if title == "" {
			common.ApiErrorMsg(c, "作品标题不能为空")
			return
		}
		fields["title"] = title
	}
	if req.Description != nil {
		fields["description"] = trimLimit(*req.Description, 1000)
	}
	if !sameAssetSelection(req.CoverAssetId, req.CoverUrl, w.CoverAssetId, w.CoverUrl) {
		req.CoverUrl, err = service.ResolveAssetMedia(userId, teamIdOf(c), &req.CoverAssetId, model.AssetTypeImage, req.CoverUrl)
		if err != nil {
			common.ApiErrorMsg(c, err.Error())
			return
		}
		cover := ""
		if req.CoverUrl != nil {
			cover = trimLimit(*req.CoverUrl, 1000)
		}
		if cover == "" {
			// 「用视频首帧」：清空封面时重新抽帧
			if w.AssetId > 0 {
				if asset, err := model.GetUserAsset(userId, w.AssetId); err == nil {
					cover = service.EnsureAssetCover(asset)
				}
			}
		}
		fields["cover_url"] = cover
		if req.CoverAssetId != 0 || cover != w.CoverUrl {
			fields["cover_asset_id"] = req.CoverAssetId
		}
	}
	if req.Category != nil {
		fields["category"] = trimLimit(*req.Category, 50)
	}
	if req.Lang != nil {
		lang := service.NormalizeWorkLang(*req.Lang)
		if lang == "" {
			common.ApiErrorMsg(c, "无效的投放地区")
			return
		}
		fields["lang"] = lang
	}
	if req.ShowProcess != nil {
		fields["show_process"] = *req.ShowProcess
	}
	if req.Status != nil {
		// 兼容原上架参数 1，实际只提交人工审核。
		if *req.Status != model.WorkStatusPublished && *req.Status != model.WorkStatusUnlisted {
			common.ApiErrorMsg(c, "无效的状态")
			return
		}
		if w.Status == model.WorkStatusRejected {
			common.ApiErrorMsg(c, "作品已被驳回，无法上架")
			return
		}
		fields["status"] = *req.Status
	}
	if len(fields) == 0 && !req.RefreshSnapshot {
		common.ApiErrorMsg(c, "没有需要更新的字段")
		return
	}
	if err := publishWork(w, fields, req.RefreshSnapshot); err != nil {
		if err == model.ErrPlaybackPending {
			common.ApiErrorMsg(c, err.Error())
			return
		}
		respondModelError(c, err, "更新失败")
		return
	}
	model.InvalidateWorkFeed()
	common.ApiSuccess(c, nil)
}

// DeleteMyWork 删除作品（DELETE /user/work/:id）。
func DeleteMyWork(c *gin.Context) {
	id := paramInt(c, "id")
	if id == 0 {
		common.ApiErrorMsg(c, "无效的作品 ID")
		return
	}
	if err := model.DeleteUserWork(c.GetInt("id"), id); err != nil {
		respondModelError(c, err, "删除失败")
		return
	}
	model.InvalidateWorkFeed()
	common.ApiSuccess(c, nil)
}

// ReportWork 举报已发布作品（POST /user/work/:id/report）。
func ReportWork(c *gin.Context) {
	id := paramInt(c, "id")
	if id == 0 {
		common.ApiErrorMsg(c, "无效的作品 ID")
		return
	}
	var req struct {
		Reason  string `json:"reason"`
		Content string `json:"content"`
	}
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiErrorMsg(c, "无效的参数")
		return
	}
	reason := trimLimit(req.Reason, 50)
	if reason == "" {
		common.ApiErrorMsg(c, "请选择举报原因")
		return
	}
	r, err := model.CreateWorkReport(c.GetInt("id"), id, reason, trimLimit(req.Content, 500))
	if err != nil {
		respondModelError(c, err, "提交失败")
		return
	}
	common.ApiSuccess(c, r)
}

// GetWorkProcess 作品制作过程（GET /work/:id/process）：已发布且作者公开时，返回发布时所在画布的节点与连线（只读）。
func GetWorkProcess(c *gin.Context) {
	id := paramInt(c, "id")
	if id == 0 {
		common.ApiErrorMsg(c, "无效的作品 ID")
		return
	}
	w, err := model.GetPublishedWork(id)
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	// 开源作品制作过程一律可看，没填制作画布时用来源画布；非开源保持原策略
	canvasId := w.ProcessCanvasId()
	if (!w.ShowProcess && !w.CanClone()) || canvasId == 0 {
		common.ApiErrorMsg(c, "作者未公开制作过程")
		return
	}
	process, err := readWorkProcess(w)
	if err != nil {
		common.ApiErrorMsg(c, "制作过程已不可用")
		return
	}
	common.ApiSuccess(c, gin.H{
		"work":   gin.H{"id": w.Id, "title": w.Title, "user_id": w.UserId, "can_clone": w.CanClone()},
		"canvas": process.Canvas, "nodes": process.Nodes, "edges": process.Edges,
	})
}
