package controller

import (
	"errors"
	"fmt"
	"io"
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

// GetMyAssets 资产列表（GET /user/asset?type=&project_id=&source=&keyword=&favorite=&sort=）。
// 按请求空间（API.md 20）：个人空间只列自己 team_id=0 的资产；团队空间列该团队的全部资产（不分上传者）。
func GetMyAssets(c *gin.Context) {
	filter := model.AssetFilter{
		UserId:          c.GetInt("id"),
		Space:           true,
		TeamId:          teamIdOf(c),
		Favorite:        c.Query("favorite") == "1",
		Sort:            strings.TrimSpace(c.Query("sort")),
		Type:            strings.TrimSpace(c.Query("type")),
		Source:          strings.TrimSpace(c.Query("source")),
		LibraryCategory: strings.TrimSpace(c.Query("category")),
		Keyword:         strings.TrimSpace(c.Query("keyword")),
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
	list, total, err := model.GetAssets(filter, parsePageInfo(c))
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	pagedResponse(c, list, total)
}

// SetMyAssetLibrary 必须显式传两个字段，避免旧表单误取消收录。
func SetMyAssetLibrary(c *gin.Context) {
	var req struct {
		Category *string `json:"category"`
		Previous *string `json:"previous_category"`
	}
	if common.DecodeJson(c.Request.Body, &req) != nil || req.Category == nil || req.Previous == nil ||
		(*req.Category != "" && !model.ValidLibraryCategory(*req.Category)) ||
		(*req.Previous != "" && !model.ValidLibraryCategory(*req.Previous)) {
		common.ApiErrorMsg(c, "无效的资产分类")
		return
	}
	err := service.SetLibraryCategory(c.GetInt("id"), teamIdOf(c), paramInt(c, "id"), *req.Previous, *req.Category)
	if errors.Is(err, model.ErrLibraryChanged) {
		common.ApiErrorData(c, err.Error(), gin.H{"reason": "library_changed"})
		return
	}
	if err != nil {
		respondModelError(c, err, "保存资产分类失败")
		return
	}
	common.ApiSuccess(c, gin.H{"library_category": *req.Category})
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
	// 资产空间（API.md 20）：传了项目就跟项目走（自己的项目，或自己所在团队的团队项目），否则用请求空间
	teamId := teamIdOf(c)
	projectId := 0
	if raw := strings.TrimSpace(c.PostForm("project_id")); raw != "" {
		projectId = queryIntFromString(raw)
		if projectId == 0 && raw != "0" {
			common.ApiErrorMsg(c, "无效的项目 ID")
			return
		}
		if projectId > 0 {
			p, ok := service.CanUploadToProject(userId, projectId)
			if !ok {
				respondModelError(c, model.ErrNotFound, "查询项目失败")
				return
			}
			teamId = p.TeamId
		}
	}
	filename := trimLimit(path.Base(header.Filename), 200)
	mimeType := header.Header.Get("Content-Type")
	if mimeType == "" || mimeType == "application/octet-stream" {
		if byExt := mime.TypeByExtension(strings.ToLower(path.Ext(filename))); byExt != "" {
			mimeType = byExt
		}
	}
	mimeType = trimLimit(mimeType, 100)

	src, err := header.Open()
	if err != nil {
		common.ApiErrorMsg(c, "读取文件失败")
		return
	}
	defer src.Close()

	key := service.NewStorageKey(filename)
	source := model.AssetSourceUpload
	purpose := ""
	intent := strings.TrimSpace(c.PostForm("source"))
	switch intent {
	case "", model.AssetSourceUpload:
	case model.AssetSourceCompose:
		if !strings.HasPrefix(mimeType, "video/") {
			common.ApiErrorMsg(c, "合成成片须为视频")
			return
		}
		source = model.AssetSourceCompose
	case model.AssetSourceMedia:
		if !strings.HasPrefix(mimeType, "image/") && !strings.HasPrefix(mimeType, "audio/") && !strings.HasPrefix(mimeType, "video/") {
			common.ApiErrorMsg(c, "加工素材须为图片、音频或视频")
			return
		}
		source = model.AssetSourceMedia
	case "cover", "skill_video":
		cover := intent == "cover"
		if projectId != 0 || (cover && !strings.HasPrefix(mimeType, "image/")) || (!cover && !strings.HasPrefix(mimeType, "video/")) {
			common.ApiErrorMsg(c, "附件类型不匹配")
			return
		}
		source, purpose = model.AssetSourceMedia, model.AssetPurposeAuxiliary
	case model.AssetPurposeAuxiliary, "avatar":
		// 仅允许小型图片。头像永远属于个人，不能落入当前团队。
		if !strings.HasPrefix(mimeType, "image/") || header.Size > 4<<20 || projectId != 0 {
			common.ApiErrorMsg(c, "辅助图片须小于或等于 4 MB")
			return
		}
		if intent == "avatar" {
			teamId = 0
		}
		source, purpose = model.AssetSourceMedia, model.AssetPurposeAuxiliary
	default:
		common.ApiErrorMsg(c, "无效的上传用途")
		return
	}
	if source == model.AssetSourceMedia || source == model.AssetSourceCompose {
		if !uploadMatchesMedia(src, mimeType) {
			common.ApiErrorMsg(c, "无法识别文件或内容与媒体类型不符")
			return
		}
	}
	asset := &model.Asset{
		UserId:     userId,
		TeamId:     teamId,
		ProjectId:  projectId,
		Type:       model.AssetTypeFromMime(mimeType),
		Name:       filename,
		StorageKey: key,
		Mime:       mimeType,
		Size:       header.Size,
		Source:     source,
		Purpose:    purpose,
	}
	reservation, existing, err := service.ReserveUpload(asset, c.GetHeader("Idempotency-Key"), src)
	if err != nil {
		common.ApiErrorMsg(c, err.Error())
		return
	}
	if existing != nil {
		common.ApiSuccess(c, existing)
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
	if asset.Type == model.AssetTypeVideo {
		go service.EnsureAssetCover(asset)
	}
	common.ApiSuccess(c, asset)
}

// 特殊用途不能只信任表单声明。仅检查允许的媒体容器，不把文件名当作内容凭据。
func uploadMatchesMedia(src io.ReadSeeker, declared string) bool {
	var header [512]byte
	n, err := io.ReadFull(src, header[:])
	if err != nil && err != io.ErrUnexpectedEOF {
		return false
	}
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return false
	}
	data := header[:n]
	kind := model.AssetTypeFromMime(declared)
	actual := model.AssetTypeFromMime(http.DetectContentType(data))
	if n >= 12 && string(data[4:8]) == "ftyp" {
		switch string(data[8:12]) {
		case "avif", "avis", "heic", "heix", "mif1":
			return kind == model.AssetTypeImage
		case "M4A ", "M4B ":
			return kind == model.AssetTypeAudio
		default:
			// 浏览器导出的 MP4 音频和视频共用容器。
			return kind == model.AssetTypeVideo || kind == model.AssetTypeAudio
		}
	}
	if kind == model.AssetTypeAudio && n >= 4 {
		if string(data[:4]) == "fLaC" || data[0] == 0xff && data[1]&0xe0 == 0xe0 && actual != model.AssetTypeImage {
			return true
		}
		if actual == model.AssetTypeVideo && http.DetectContentType(data) == "video/webm" {
			return true
		}
	}
	return (kind == model.AssetTypeImage || kind == model.AssetTypeVideo || kind == model.AssetTypeAudio) && actual == kind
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

// ToggleAssetFavorite 收藏归个人，允许收藏当前团队空间里队友的素材。
func ToggleAssetFavorite(c *gin.Context) {
	id := paramInt(c, "id")
	if id == 0 {
		common.ApiErrorMsg(c, "无效的资产 ID")
		return
	}
	favorited, err := model.ToggleAssetFavorite(c.GetInt("id"), teamIdOf(c), id)
	if err != nil {
		respondModelError(c, err, "更新收藏失败")
		return
	}
	common.ApiSuccess(c, gin.H{"favorited": favorited})
}

// DeleteMyAsset 仅将当前空间本人拥有的资产移入回收站。
func DeleteMyAsset(c *gin.Context) {
	userId := c.GetInt("id")
	id := paramInt(c, "id")
	if id == 0 {
		common.ApiErrorMsg(c, "无效的资产 ID")
		return
	}
	teamId := teamIdOf(c)
	if err := model.RequireOwnedSpaceAsset(userId, teamId, id); err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	// force 仍可传入，但不能绕过旧业务和新绑定保护。
	if err := model.DeleteUserAsset(userId, teamId, id); err != nil {
		respondModelError(c, err, "删除失败")
		return
	}
	common.ApiSuccess(c, nil)
}

const assetTrashBatchLimit = 100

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

// TrashMyAssets 多选进回收站（POST /user/asset/delete { ids, force }）。
// 保留 force 参数的兼容性，但有依赖的记录只在 protected 返回 ID，避免暴露其它空间内容。
func TrashMyAssets(c *gin.Context) {
	var req struct {
		Ids []int `json:"ids"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		common.ApiErrorMsg(c, "无效的参数")
		return
	}
	ids := normalizeAssetIds(req.Ids)
	if len(ids) == 0 {
		common.ApiErrorMsg(c, "请选择要删除的素材")
		return
	}
	if len(ids) > assetTrashBatchLimit {
		common.ApiErrorMsg(c, "一次最多删除 100 条素材")
		return
	}
	userId := c.GetInt("id")
	teamId := teamIdOf(c)
	result, err := model.TrashUserAssets(userId, teamId, ids)
	if err != nil {
		respondModelError(c, err, "删除失败")
		return
	}
	common.ApiSuccess(c, result)
}

// GetMyTrashAssets 资产回收站（GET /user/asset/trash?source=）。
func GetMyTrashAssets(c *gin.Context) {
	list, total, err := model.GetUserTrashAssets(c.GetInt("id"), teamIdOf(c), strings.TrimSpace(c.Query("source")), parsePageInfo(c))
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	pagedResponse(c, list, total)
}

// PurgeMyAsset 彻底删除当前空间本人的回收站记录。单条拒绝保留明确的失败原因。
func PurgeMyAsset(c *gin.Context) {
	id := paramInt(c, "id")
	if id == 0 {
		common.ApiErrorMsg(c, "无效的资产 ID")
		return
	}
	if !model.StorageTrackingEnabled(model.DB) {
		_, err := model.PurgeUserAsset(c.GetInt("id"), teamIdOf(c), id)
		respondModelError(c, err, "删除失败")
		return
	}
	purgeAssets(c, []int{id}, true)
}

func BatchPurgeMyAssets(c *gin.Context) {
	var req struct {
		IDs []int `json:"ids"`
	}
	if c.ShouldBindJSON(&req) != nil || len(req.IDs) == 0 || len(req.IDs) > assetTrashBatchLimit {
		common.ApiErrorMsg(c, "一次请选择 1 至 100 条回收站素材")
		return
	}
	ids := normalizeAssetIds(req.IDs)
	if len(ids) == 0 {
		common.ApiErrorMsg(c, "无效的资产 ID")
		return
	}
	purgeAssets(c, ids, false)
}

func purgeAssets(c *gin.Context, ids []int, single bool) {
	result, err := service.PurgeAssets(c.Request.Context(), c.GetInt("id"), teamIdOf(c), ids)
	if err != nil {
		respondModelError(c, err, "无法核验回收站素材")
		return
	}
	if single && len(result.Purged) == 0 {
		switch {
		case len(result.Missing) > 0:
			common.ApiErrorData(c, "素材已不存在或不在当前回收站", gin.H{"reason": "not_found"})
		case len(result.Protected) > 0:
			common.ApiErrorData(c, "素材仍被使用，无法彻底删除", gin.H{"reason": "asset_protected"})
		default:
			common.ApiErrorData(c, "原始文件或封面尚未完成核验，已保留在回收站", gin.H{"reason": "asset_check_incomplete"})
		}
		return
	}
	common.ApiSuccess(c, result)
}

// RestoreMyAsset 恢复资产（POST /user/asset/:id/restore）。
func RestoreMyAsset(c *gin.Context) {
	id := paramInt(c, "id")
	if id == 0 {
		common.ApiErrorMsg(c, "无效的资产 ID")
		return
	}
	if err := service.RestoreLibraryAsset(c.GetInt("id"), teamIdOf(c), id, false); err != nil {
		respondModelError(c, err, "恢复失败")
		return
	}
	common.ApiSuccess(c, nil)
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
	if err == nil && asset.IsAuxiliary() {
		err = model.ErrNotFound
	}
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	if err := model.AttachAssetFavorites(c.GetInt("id"), []*model.Asset{asset}); err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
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
	common.ApiSuccess(c, gin.H{"refs": refs})
}

// ImportMyAssets POST /user/asset/import：把别的空间的资产引入当前空间（API.md 36.1，跨画布粘贴用）。
func ImportMyAssets(c *gin.Context) {
	var req struct {
		AssetIds []int `json:"asset_ids"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || len(req.AssetIds) == 0 {
		common.ApiErrorMsg(c, "请指定要引入的素材")
		return
	}
	res, err := service.ImportAssets(c.GetInt("id"), teamIdOf(c), req.AssetIds)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, res)
}
