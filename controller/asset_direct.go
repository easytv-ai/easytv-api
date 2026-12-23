package controller

import (
	"bytes"
	"encoding/base64"
	"errors"
	"path"
	"strconv"
	"strings"

	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/service"

	"github.com/gin-gonic/gin"
)

type directUploadInitReq struct {
	Filename        string `json:"filename"`
	Size            int64  `json:"size"`
	Mime            string `json:"mime"`
	Source          string `json:"source"`
	ProjectId       *int   `json:"project_id"`
	CanvasId        int    `json:"canvas_id"`
	LibraryCategory string `json:"library_category"`
	Header          string `json:"header"`
}

type directUploadTicketReq struct {
	Ticket string `json:"ticket"`
}

// InitDirectUpload 签发 OSS 分片直传凭证（POST /user/asset/upload/init）。
func InitDirectUpload(c *gin.Context) {
	userId := c.GetInt("id")
	var req directUploadInitReq
	if common.DecodeJson(c.Request.Body, &req) != nil || req.Size <= 0 {
		common.ApiErrorMsg(c, "请选择要上传的文件")
		return
	}
	filename := trimLimit(path.Base(strings.TrimSpace(req.Filename)), 200)
	if filename == "" || filename == "." || filename == "/" {
		common.ApiErrorMsg(c, "请选择要上传的文件")
		return
	}
	if req.Size > service.UploadDirectMaxBytes {
		common.ApiErrorMsg(c, service.DirectTooLargeMessage())
		return
	}
	projectRaw, canvasRaw := "", ""
	if req.ProjectId != nil {
		projectRaw = strconv.Itoa(*req.ProjectId)
	}
	if req.CanvasId > 0 {
		canvasRaw = strconv.Itoa(req.CanvasId)
	}
	teamId, projectId, ok := resolveUploadTarget(c, projectRaw, canvasRaw)
	if !ok {
		return
	}
	mimeType := guessUploadMime(filename, req.Mime)
	source, purpose, teamId, intentErr := applyUploadIntent(strings.TrimSpace(req.Source), mimeType, req.Size, projectId, teamId)
	if intentErr != "" {
		common.ApiErrorMsg(c, intentErr)
		return
	}
	if source == model.AssetSourceMedia || source == model.AssetSourceCompose {
		head, err := base64.StdEncoding.DecodeString(strings.TrimSpace(req.Header))
		if err != nil || !service.UploadMatchesMedia(bytes.NewReader(head), mimeType) {
			common.ApiErrorMsg(c, "无法识别文件或内容与媒体类型不符")
			return
		}
	}
	category := strings.TrimSpace(req.LibraryCategory)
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
		StorageKey:      service.NewStorageKey(filename),
		Mime:            mimeType,
		Size:            req.Size,
		Source:          source,
		Purpose:         purpose,
	}
	session, existing, err := service.BeginDirectUpload(asset, c.GetHeader("Idempotency-Key"))
	if err != nil {
		respondDirectUploadError(c, err)
		return
	}
	if existing != nil {
		existing.SourceExpiresAt = 0
		common.ApiSuccess(c, gin.H{"asset": existing})
		return
	}
	common.ApiSuccess(c, session)
}

// CompleteDirectUpload 合并分片并登记资产（POST /user/asset/upload/complete）。
func CompleteDirectUpload(c *gin.Context) {
	var req directUploadTicketReq
	if common.DecodeJson(c.Request.Body, &req) != nil || strings.TrimSpace(req.Ticket) == "" {
		common.ApiErrorMsg(c, "直传凭证无效")
		return
	}
	asset, err := service.CompleteDirectUpload(c.GetInt("id"), req.Ticket)
	if err != nil {
		respondDirectUploadError(c, err)
		return
	}
	assetResponse(c, *asset)
}

// AbortDirectUpload 取消未完成的分片直传（POST /user/asset/upload/abort）。
func AbortDirectUpload(c *gin.Context) {
	var req directUploadTicketReq
	if common.DecodeJson(c.Request.Body, &req) != nil || strings.TrimSpace(req.Ticket) == "" {
		common.ApiErrorMsg(c, "直传凭证无效")
		return
	}
	if err := service.AbortDirectUpload(c.GetInt("id"), req.Ticket); err != nil {
		respondDirectUploadError(c, err)
		return
	}
	common.ApiSuccess(c, gin.H{"aborted": true})
}

func respondDirectUploadError(c *gin.Context, err error) {
	if errors.Is(err, service.ErrDirectUnavailable) {
		common.ApiErrorData(c, err.Error(), gin.H{"reason": "direct_unavailable"})
		return
	}
	msg := err.Error()
	if strings.Contains(msg, "超过大小限制") || strings.Contains(msg, "直传凭证") || strings.Contains(msg, "分片") ||
		strings.Contains(msg, "上传") || strings.Contains(msg, "无法识别") || strings.Contains(msg, "文件为空") {
		common.ApiErrorMsg(c, msg)
		return
	}
	common.SysError("direct upload: " + msg)
	common.ApiErrorMsg(c, "文件保存失败")
}
