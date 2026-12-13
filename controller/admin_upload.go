package controller

import (
	"mime"
	"path"
	"strings"

	"easytv-api/common"
	"easytv-api/service"

	"github.com/gin-gonic/gin"
)

// AdminUpload 后台运营素材上传（POST /admin/upload）：Banner、活动图、技能 / 风格 / 作品封面。
// 只把文件存进当前存储并返回地址，不建资产行——这些图属于平台，不该落进某位管理员的个人资产库、
// 占他的云存储额度，更不该因为他在创作台删了一条资产就让线上的图裂掉。
func AdminUpload(c *gin.Context) {
	if service.DefaultStorage == nil {
		common.ApiErrorMsg(c, "存储未初始化")
		return
	}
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
	filename := trimLimit(path.Base(header.Filename), 200)
	// 类型按扩展名定，不信请求头：这里只收图片和视频
	mimeType := mime.TypeByExtension(strings.ToLower(path.Ext(filename)))
	// SVG 里能带脚本，直接打开上传地址就会在本站域名下执行，这里不收
	if strings.HasPrefix(mimeType, "image/svg") || (!strings.HasPrefix(mimeType, "image/") && !strings.HasPrefix(mimeType, "video/")) {
		common.ApiErrorMsg(c, "只支持图片或视频文件")
		return
	}
	src, err := header.Open()
	if err != nil {
		common.ApiErrorMsg(c, "读取文件失败")
		return
	}
	defer src.Close()
	url, err := service.DefaultStorage.Save(service.NewStorageKey(filename), src)
	if err != nil {
		common.SysError("admin upload save failed: " + err.Error())
		common.ApiErrorMsg(c, "文件保存失败")
		return
	}
	common.ApiSuccess(c, gin.H{"url": url, "mime": mimeType, "size": header.Size})
}
