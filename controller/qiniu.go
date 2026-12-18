package controller

import (
	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/service"
	"easytv-api/setting"
	"strings"

	"github.com/gin-gonic/gin"
)

// GetQiniuUploadToken 获取七牛上传 Token（GET /user/qiniu/upload-token?key=，UserAuth）。
// 返回 up_token / upload_token / bucket / domain，供前端直传七牛。
func GetQiniuUploadToken(c *gin.Context) {
	if !setting.IsQiniuEnabled() {
		common.ApiErrorMsg(c, "七牛存储未启用，请先在管理端配置 QiniuAccessKey / QiniuSecretKey")
		return
	}
	key := c.Query("key")
	if key == "" {
		key = service.GenerateQiniuKey("")
	}
	if len(key) > 1024 || strings.HasPrefix(key, "/") || strings.Contains(key, "..") || strings.ContainsAny(key, "\\\r\n\x00") {
		common.ApiErrorMsg(c, "上传路径不合法")
		return
	}
	bucket := setting.GetQiniuBucketName()
	// A direct-upload token is not evidence that a transfer completed.
	// Reserve a single key and never make it eligible for URL resolution.
	if model.StorageTrackingEnabled(model.DB) {
		file, err := model.BeginStorageFile(model.DB, "qiniu", "", bucket, key)
		if err != nil || model.FinishStorageFile(model.DB, file.Id, "", "", 0, false) != nil {
			common.ApiErrorMsg(c, "无法登记上传，请获取新的文件路径")
			return
		}
	}
	token := service.GenerateQiniuUploadToken(bucket, key)
	common.ApiSuccess(c, gin.H{
		"key":          key,
		"up_token":     token,
		"upload_token": token,
		"bucket":       bucket,
		"domain":       setting.GetQiniuDomain(),
	})
}

// GetQiniuKey 获取七牛存储 key（GET /user/qiniu/key?suffix=）。
func GetQiniuKey(c *gin.Context) {
	if !setting.IsQiniuEnabled() {
		common.ApiErrorMsg(c, "七牛存储未启用，请先在管理后台配置七牛存储")
		return
	}
	suffix := c.DefaultQuery("suffix", "")
	key := service.GenerateQiniuKey(suffix)
	common.ApiSuccess(c, gin.H{
		"key":    key,
		"domain": setting.GetQiniuDomain(),
	})
}
