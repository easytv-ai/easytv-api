package controller

import (
	"net/http"

	"easytv-api/common"
	"easytv-api/service"
	"github.com/gin-gonic/gin"
)

type videoPartRequest struct {
	SessionId   string `json:"session_id"`
	PartNumber  int    `json:"part_number"`
	PartNumbers []int  `json:"part_numbers"`
}

// 控制接口只接受元数据。视频内容从浏览器直接 PUT 到限时授权的 OSS 分片。
func bindVideoRequest(c *gin.Context, req any) bool {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 8<<10)
	if c.ShouldBindJSON(req) != nil {
		common.ApiErrorMsg(c, "上传参数不正确")
		return false
	}
	return true
}

func InitAssetMultipart(c *gin.Context) {
	var req service.VideoUploadRequest
	if !bindVideoRequest(c, &req) {
		return
	}
	result, err := service.InitVideoUpload(c.Request.Context(), c.GetInt("id"), teamIdOf(c), req)
	if err != nil {
		common.ApiErrorMsg(c, err.Error())
		return
	}
	common.ApiSuccess(c, result)
}

func SignAssetMultipartPart(c *gin.Context) {
	var req videoPartRequest
	if !bindVideoRequest(c, &req) {
		return
	}
	signed, err := service.SignVideoParts(c.GetInt("id"), teamIdOf(c), req.SessionId, req.PartNumber, req.PartNumbers)
	if err != nil {
		common.ApiErrorMsg(c, err.Error())
		return
	}
	c.Header("Cache-Control", "no-store")
	common.ApiSuccess(c, signed)
}

func CompleteAssetMultipart(c *gin.Context) {
	var req videoPartRequest
	if !bindVideoRequest(c, &req) {
		return
	}
	a, err := service.CompleteVideoUpload(c.Request.Context(), c.GetInt("id"), teamIdOf(c), req.SessionId)
	if err != nil {
		common.ApiErrorMsg(c, err.Error())
		return
	}
	assetResponse(c, *a)
}

func AbortAssetMultipart(c *gin.Context) {
	var req videoPartRequest
	if !bindVideoRequest(c, &req) {
		return
	}
	err := service.AbortVideoUpload(c.Request.Context(), c.GetInt("id"), teamIdOf(c), req.SessionId)
	if err != nil {
		common.ApiErrorMsg(c, err.Error())
		return
	}
	common.ApiSuccess(c, gin.H{})
}
