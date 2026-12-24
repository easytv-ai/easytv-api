package controller

import (
	"errors"
	"fmt"
	"mime"
	"net/http"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"

	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/service"

	"github.com/gin-gonic/gin"
)

// ===== 资产（用户侧）=====

// GetMyAssets 资产列表（GET /user/asset?type=&project_id=&source=&keyword=&sort=）。
// 按请求空间（API.md 20）：个人空间只列自己 team_id=0 的资产；团队空间列该团队的全部资产（不分上传者）。
func GetExpiringAssets(c *gin.Context) {
	q := c.Request.URL.Query()
	if q.Get("source") == "" {
		q.Set("source", "generated")
	}
	q.Set("retention", "expiring")
	c.Request.URL.RawQuery = q.Encode()
	GetMyAssets(c)
}

func GetMyAssets(c *gin.Context) {
	listAssets(c, false)
}

func GetMyAssetGroups(c *gin.Context) {
	listAssets(c, true)
}

func listAssets(c *gin.Context, grouped bool) {
	filter := model.AssetFilter{
		ProjectState: c.Query("project_state"), Retention: c.Query("retention"),
		UserId:          c.GetInt("id"),
		Space:           true,
		TeamId:          teamIdOf(c),
		Sort:            strings.TrimSpace(c.Query("sort")),
		Type:            strings.TrimSpace(c.Query("type")),
		Source:          strings.TrimSpace(c.Query("source")),
		LibraryCategory: strings.TrimSpace(c.Query("category")),
		Keyword:         strings.TrimSpace(c.Query("keyword")),
	}
	if !filter.ValidLifecycle() {
		common.ApiErrorMsg(c, "无效的保留状态或项目筛选")
		return
	}
	if !grouped {
		filter.GroupVersions = c.Query("group_versions") == "1"
		filter.VersionsOf = queryInt(c, "versions_of", 0)
		if filter.VersionsOf < 0 || filter.GroupVersions && filter.VersionsOf != 0 {
			common.ApiErrorMsg(c, "无效的版本筛选")
			return
		}
		if filter.Keyword != "" {
			for _, s := range strings.Split(c.Query("alias_ids"), ",") {
				if id := queryIntFromString(s); id > 0 && len(filter.AliasIDs) < 200 {
					filter.AliasIDs = append(filter.AliasIDs, id)
				}
			}
		}
	}
	if filter.LibraryCategory != "" && (!filter.IsLibrary() || !model.ValidLibraryCategory(filter.LibraryCategory)) {
		common.ApiErrorMsg(c, "无效的资产分类")
		return
	}
	if strings.TrimSpace(c.Query("project_id")) != "" {
		filter.ProjectId = queryInt(c, "project_id", -1)
		if filter.ProjectId < 0 {
			common.ApiErrorMsg(c, "无效的项目 ID")
			return
		}
		filter.Unassigned = filter.ProjectId == 0
	}
	if filter.Type != "" && !model.IsValidAssetType(filter.Type) {
		common.ApiErrorMsg(c, "无效的资产类型")
		return
	}
	if grouped {
		groups, total, err := model.GetAssetGroups(filter, parsePageInfo(c))
		if err != nil {
			respondModelError(c, err, "查询项目分组失败")
			return
		}
		pagedResponse(c, groups, total)
		return
	}
	list, total, err := model.GetAssets(filter, parsePageInfo(c))
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	if filter.Retention == "expiring" {
		p := model.CurrentRetentionPolicy()
		common.ApiSuccess(c, gin.H{
			"items": list, "total": total,
			"retention_policy": gin.H{
				"enabled": p.Enabled, "generated_days": p.GeneratedDays, "compose_days": p.ComposeDays,
				"upload_days": p.UploadDays, "notice_days": p.NoticeDays,
			},
		})
		return
	}
	pagedResponse(c, list, total)
}

// SetMyAssetLibrary 必须显式传两个字段，避免旧表单误取消收录。
func SetMyAssetLibrary(c *gin.Context) {
	var req struct {
		Category   *string `json:"category"`
		Previous   *string `json:"previous_category"`
		PurgeFiles bool    `json:"purge_files"`
	}
	if common.DecodeJson(c.Request.Body, &req) != nil || req.Category == nil || req.Previous == nil ||
		(*req.Category != "" && !model.ValidLibraryCategory(*req.Category)) ||
		(*req.Previous != "" && !model.ValidLibraryCategory(*req.Previous)) ||
		(req.PurgeFiles && (*req.Category != "" || *req.Previous == "")) {
		common.ApiErrorMsg(c, "无效的资产分类")
		return
	}
	var err error
	data := gin.H{"library_category": *req.Category}
	if req.PurgeFiles {
		ids := []int{paramInt(c, "id")}
		var result *model.AssetRemoval
		result, err = service.RemoveAssets(c.Request.Context(), c.GetInt("id"), teamIdOf(c), model.AssetRemovalRequest{
			Scope: model.AssetLibrary, IDs: ids, PreviousCategory: *req.Previous, PurgeFiles: true, PurgeIDs: ids,
		})
		if err == nil {
			data["files_paused"] = result.FilesPaused
			data["queued_ids"], data["kept_ids"] = result.QueuedIDs, result.KeptIDs
		}
	} else {
		err = service.SetLibraryCategory(c.GetInt("id"), teamIdOf(c), paramInt(c, "id"), *req.Previous, *req.Category)
	}
	if errors.Is(err, model.ErrLibraryChanged) {
		common.ApiErrorData(c, err.Error(), gin.H{"reason": "library_changed"})
		return
	}
	if err != nil {
		respondModelError(c, err, "保存资产分类失败")
		return
	}
	common.ApiSuccess(c, data)
}

// uploadFormOverhead multipart 表单在文件之外的开销余量（分隔符、各 part 的头、project_id 等文本字段）。
const uploadFormOverhead = 1 << 20

// limitUploadBody 把请求体限制在「单文件上限 + 表单开销」以内，必须在解析表单之前调用。
// Content-Length 已经超限的直接拒绝（返回 false），一个字节都不读；
// 没带长度或谎报长度的，读到上限时由 MaxBytesReader 截断，见 isBodyTooLarge。
func limitUploadBody(c *gin.Context) bool {
	limit := service.UploadMaxBytes + uploadFormOverhead
	if c.Request.ContentLength > limit {
		return false
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, limit)
	return true
}

// isBodyTooLarge 解析表单失败是不是因为撞上了 limitUploadBody 的上限。
func isBodyTooLarge(err error) bool {
	var tooLarge *http.MaxBytesError
	return errors.As(err, &tooLarge)
}

func uploadTooLargeMsg() string {
	return fmt.Sprintf("文件超过大小限制（单个文件最大 %d MB）", service.UploadMaxBytes>>20)
}

func resolveUploadTarget(c *gin.Context, projectRaw, canvasRaw string) (teamId, projectId int, ok bool) {
	userId := c.GetInt("id")
	teamId = teamIdOf(c)
	projectRaw, canvasRaw = strings.TrimSpace(projectRaw), strings.TrimSpace(canvasRaw)
	if projectRaw != "" {
		projectId = queryIntFromString(projectRaw)
		if projectId == 0 && projectRaw != "0" {
			common.ApiErrorMsg(c, "无效的项目 ID")
			return 0, 0, false
		}
		if projectId > 0 {
			p, can := service.CanUploadToProject(userId, projectId)
			if !can {
				respondModelError(c, model.ErrNotFound, "查询项目失败")
				return 0, 0, false
			}
			teamId = p.TeamId
		}
	}
	if canvasRaw != "" && canvasRaw != "0" {
		id := queryIntFromString(canvasRaw)
		cv, perm, err := service.CanvasAccess(userId, id)
		if id <= 0 || err != nil || !service.CanvasWritable(perm) || (projectId != 0 && projectId != cv.ProjectId) {
			common.ApiErrorMsg(c, "画布不存在或无权编辑")
			return 0, 0, false
		}
		projectId = cv.ProjectId
		if projectId > 0 {
			p, can := service.CanUploadToProject(userId, projectId)
			if !can || p.TeamId != teamIdOf(c) {
				common.ApiErrorMsg(c, "画布所属空间已变化")
				return 0, 0, false
			}
			teamId = p.TeamId
		} else if teamId != 0 {
			common.ApiErrorMsg(c, "画布所属空间已变化")
			return 0, 0, false
		}
	}
	return teamId, projectId, true
}

func applyUploadIntent(intent, mimeType string, size int64, projectId, teamId int) (source, purpose string, nextTeam int, errMsg string) {
	nextTeam = teamId
	source = model.AssetSourceUpload
	switch intent {
	case "", model.AssetSourceUpload:
	case model.AssetSourceCompose:
		if !strings.HasPrefix(mimeType, "video/") {
			return "", "", teamId, "合成成片须为视频"
		}
		source = model.AssetSourceCompose
	case model.AssetSourceMedia:
		if !strings.HasPrefix(mimeType, "image/") && !strings.HasPrefix(mimeType, "audio/") && !strings.HasPrefix(mimeType, "video/") {
			return "", "", teamId, "加工素材须为图片、音频或视频"
		}
		source = model.AssetSourceMedia
	case "cover", "skill_video":
		cover := intent == "cover"
		if projectId != 0 || (cover && !strings.HasPrefix(mimeType, "image/")) || (!cover && !strings.HasPrefix(mimeType, "video/")) {
			return "", "", teamId, "附件类型不匹配"
		}
		source, purpose = model.AssetSourceMedia, model.AssetPurposeAuxiliary
	case model.AssetPurposeAuxiliary, "avatar":
		if !strings.HasPrefix(mimeType, "image/") || size > 4<<20 || projectId != 0 {
			return "", "", teamId, "辅助图片须小于或等于 4 MB"
		}
		if intent == "avatar" {
			nextTeam = 0
		}
		source, purpose = model.AssetSourceMedia, model.AssetPurposeAuxiliary
	default:
		return "", "", teamId, "无效的上传用途"
	}
	return source, purpose, nextTeam, ""
}

func guessUploadMime(filename, mimeType string) string {
	mimeType = strings.TrimSpace(mimeType)
	if mimeType == "" || mimeType == "application/octet-stream" {
		if byExt := mime.TypeByExtension(strings.ToLower(path.Ext(filename))); byExt != "" {
			mimeType = byExt
		}
	}
	return trimLimit(mimeType, 100)
}

// UploadAsset 上传资产（POST /user/asset/upload，multipart 字段 file，可选 project_id）。
func UploadAsset(c *gin.Context) {
	userId := c.GetInt("id")
	if service.DefaultStorage == nil {
		common.ApiErrorMsg(c, "存储未初始化")
		return
	}
	// 先限制请求体再解析表单：FormFile 会把整个 body 读完（超过 32MB 的部分落到临时盘），
	// 不设上限的话登录用户可以用超大 body 写满临时盘。
	if !limitUploadBody(c) {
		common.ApiErrorMsg(c, uploadTooLargeMsg())
		return
	}
	header, err := c.FormFile("file")
	if err != nil {
		if isBodyTooLarge(err) {
			common.ApiErrorMsg(c, uploadTooLargeMsg())
			return
		}
		common.ApiErrorMsg(c, "请选择要上传的文件")
		return
	}
	if header.Size <= 0 {
		common.ApiErrorMsg(c, "文件为空")
		return
	}
	if header.Size > service.UploadMaxBytes {
		common.ApiErrorMsg(c, uploadTooLargeMsg())
		return
	}
	teamId, projectId, ok := resolveUploadTarget(c, c.PostForm("project_id"), c.PostForm("canvas_id"))
	if !ok {
		return
	}
	filename := trimLimit(path.Base(header.Filename), 200)
	mimeType := guessUploadMime(filename, header.Header.Get("Content-Type"))

	src, err := header.Open()
	if err != nil {
		common.ApiErrorMsg(c, "读取文件失败")
		return
	}
	defer src.Close()

	key := service.NewStorageKey(filename)
	source, purpose, teamId, intentErr := applyUploadIntent(strings.TrimSpace(c.PostForm("source")), mimeType, header.Size, projectId, teamId)
	if intentErr != "" {
		common.ApiErrorMsg(c, intentErr)
		return
	}
	if source == model.AssetSourceMedia || source == model.AssetSourceCompose {
		if !service.UploadMatchesMedia(src, mimeType) {
			common.ApiErrorMsg(c, "无法识别文件或内容与媒体类型不符")
			return
		}
	}
	category := strings.TrimSpace(c.PostForm("library_category"))
	if category != "" && (source != model.AssetSourceUpload || !model.ValidLibraryCategory(category)) {
		common.ApiErrorMsg(c, "无效的资产收录分类")
		return
	}
	asset := &model.Asset{
		LibraryCategory: category,
		UserId:          userId,
		TeamId:          teamId,
		ProjectId:       projectId,
		Type:            model.AssetTypeFromMime(mimeType),
		Name:            filename,
		StorageKey:      key,
		Mime:            mimeType,
		Size:            header.Size,
		Source:          source,
		Purpose:         purpose,
	}
	reservation, existing, err := service.ReserveUpload(asset, c.GetHeader("Idempotency-Key"), src)
	if err != nil {
		common.ApiErrorMsg(c, err.Error())
		return
	}
	if existing != nil {
		assetResponse(c, *existing)
		return
	}
	defer reservation.Release()
	asset.Url, err = service.SaveStorageObject(key, src)
	if err != nil {
		common.SysError("asset save failed: " + err.Error())
		common.ApiErrorMsg(c, "文件保存失败")
		return
	}
	if asset.Type == model.AssetTypeImage {
		if _, err := src.Seek(0, 0); err == nil {
			asset.Width, asset.Height = service.ReadImageDimensions(src)
		}
	}
	if err := reservation.Commit(asset); err != nil {
		service.RemoveStored(key)
		respondModelError(c, err, "写入资产记录失败")
		return
	}
	assetResponse(c, *asset)
	if asset.Type == model.AssetTypeVideo {
		go service.EnsureAssetCover(asset)
	}
}

func GetMyAssetNames(c *gin.Context) {
	var req struct {
		IDs []int `json:"ids"`
	}
	if c.ShouldBindJSON(&req) != nil || len(req.IDs) == 0 || len(req.IDs) > 200 {
		common.ApiErrorMsg(c, "无效的资产列表")
		return
	}
	rows, err := model.AssetNames(c.GetInt("id"), teamIdOf(c), normalizeAssetIds(req.IDs))
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	common.ApiSuccess(c, rows)
}

// RenameMyAsset 只修改展示名，不移动存储文件。
func RenameMyAsset(c *gin.Context) {
	id := paramInt(c, "id")
	var req struct {
		Name string `json:"name"`
	}
	if id == 0 || c.ShouldBindJSON(&req) != nil {
		common.ApiErrorMsg(c, "无效的参数")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || utf8.RuneCountInString(name) > 200 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		common.ApiErrorMsg(c, "请输入 1 到 200 个字符的素材名称")
		return
	}
	if err := model.RenameAsset(c.GetInt("id"), teamIdOf(c), id, name); err != nil {
		respondModelError(c, err, "重命名失败")
		return
	}
	common.ApiSuccess(c, gin.H{"name": name})
}

// normalizeAssetIds 去掉非法和重复的 id，保持原顺序。
func normalizeAssetIds(ids []int) []int {
	seen := make(map[int]struct{}, len(ids))
	out := make([]int, 0, len(ids))
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

// RemoveMyAssets 必须明确指定列表，旧客户端不能凭 ID 同时删掉多个入口。
func RemoveMyAssets(c *gin.Context) {
	var req model.AssetRemovalRequest
	if c.ShouldBindJSON(&req) != nil || !req.Valid() {
		common.ApiErrorMsg(c, "请指定资产列表并选择 1 至 100 条不同的记录")
		return
	}
	result, err := service.RemoveAssets(c.Request.Context(), c.GetInt("id"), teamIdOf(c), req)
	if err != nil {
		respondModelError(c, err, "移除资产记录失败")
		return
	}
	common.ApiSuccess(c, result)
}

// queryIntFromString 表单字段转正整数，非法返回 0。
func queryIntFromString(raw string) int {
	v := 0
	for _, ch := range raw {
		if ch < '0' || ch > '9' {
			return 0
		}
		v = v*10 + int(ch-'0')
		if v > 1<<30 {
			return 0
		}
	}
	return v
}

// GetMyAsset 单个资产（GET /user/asset/:id），画布从外部带 asset 参数进入时用。
// 自己的资产，或团队空间里该团队的资产（API.md 20）。
func GetMyAsset(c *gin.Context) {
	id := paramInt(c, "id")
	if id == 0 {
		common.ApiErrorMsg(c, "无效的资产 ID")
		return
	}
	asset, err := service.UsableAsset(c.GetInt("id"), teamIdOf(c), id)
	if err == nil && (asset.IsAuxiliary() || asset.SourceRemoveReason == "expired") {
		err = model.ErrNotFound
	}
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	if err := model.DecorateAssetDetail(asset, c.GetInt("id")); err != nil {
		respondModelError(c, err, "查询素材状态失败")
		return
	}
	common.ApiSuccess(c, *asset)
}

// 单条读取和上传未计算当前有效期限，避免把内部登记时间当成项目素材的到期日。
// 用户可见的倒计时由资产列表综合来源、收录、引用和策略计算。
func assetResponse(c *gin.Context, asset model.Asset) {
	asset.SourceExpiresAt = 0
	common.ApiSuccess(c, asset)
}

// GetMyAssetRefs GET /user/asset/:id/refs：素材被哪些画布节点 / 主体 / 作品 / 成片时间线引用。
func GetMyAssetRefs(c *gin.Context) {
	userId := c.GetInt("id")
	id := paramInt(c, "id")
	if err := model.RequireOwnedSpaceAsset(userId, teamIdOf(c), id); err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	refs, err := service.FindAssetRefs(userId, teamIdOf(c), id)
	if err != nil {
		respondModelError(c, err, "查询引用失败")
		return
	}
	extra, err := model.AdditionalProtection(userId, teamIdOf(c), id)
	if err != nil {
		respondModelError(c, err, "查询引用失败")
		return
	}
	if extra.Other || (extra.Known && len(refs) == 0) {
		refs = append(refs, service.AssetRef{Type: "protected"})
	}
	if extra.Versions > 0 {
		refs = append(refs, service.AssetRef{Type: "version", Count: extra.Versions})
	}
	common.ApiSuccess(c, gin.H{"refs": refs})
}

func HoldMyAssets(c *gin.Context) {
	var req struct {
		IDs      []int `json:"ids"`
		CanvasID int   `json:"canvas_id"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.CanvasID <= 0 || len(req.IDs) == 0 || len(req.IDs) > 200 {
		common.ApiErrorMsg(c, "请指定画布和 1 到 200 条素材")
		return
	}
	missing, err := model.HoldDraftAssets(c.Request.Context(), c.GetInt("id"), teamIdOf(c), req.CanvasID, req.IDs)
	if err != nil {
		respondModelError(c, err, "暂时无法确认素材状态，请重试")
		return
	}
	common.ApiSuccess(c, gin.H{"missing": missing})
}

// ImportMyAssets POST /user/asset/import：把别的空间的资产引入当前空间（API.md 36.1，跨画布粘贴用）。
func ImportMyAssets(c *gin.Context) {
	var req struct {
		AssetIds []int `json:"asset_ids"`
		Atomic   bool  `json:"atomic"`
		CanvasID int   `json:"canvas_id"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || len(req.AssetIds) == 0 {
		common.ApiErrorMsg(c, "请指定要引入的素材")
		return
	}
	res, err := service.ImportCanvasAssets(c.Request.Context(), c.GetInt("id"), teamIdOf(c), req.AssetIds, req.Atomic, req.CanvasID)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, res)
}
