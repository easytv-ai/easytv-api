package controller

import (
	"easytv-api/common"
	"easytv-api/service"

	"github.com/gin-gonic/gin"
)

func AdminGetVideoConfig(c *gin.Context) {
	common.ApiSuccess(c, service.AdminVideoConfig())
}

func AdminUpdateVideoConfig(c *gin.Context) {
	var patch service.VideoConfigPatch
	if err := common.DecodeJson(c.Request.Body, &patch); err != nil {
		common.ApiErrorMsg(c, "无效的视频设置")
		return
	}
	if err := service.UpdateVideoConfig(patch); err != nil {
		common.ApiErrorMsg(c, err.Error())
		return
	}
	AdminGetVideoConfig(c)
}
