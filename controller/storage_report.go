package controller

import (
	"easytv-api/common"
	"easytv-api/model"
	"github.com/gin-gonic/gin"
)

func PreviewAssetTrash(c *gin.Context) {
	var req struct {
		Ids []int `json:"ids"`
	}
	if c.ShouldBindJSON(&req) != nil {
		common.ApiErrorMsg(c, "无效的参数")
		return
	}
	ids := normalizeAssetIds(req.Ids)
	if len(ids) == 0 || len(ids) > assetTrashBatchLimit {
		common.ApiErrorMsg(c, "请选择 1 至 100 个素材")
		return
	}
	result, err := model.PreviewAssetImpact(c.GetInt("id"), teamIdOf(c), ids)
	if err != nil {
		respondModelError(c, err, "清理预览已变化，请刷新后重试")
		return
	}
	common.ApiSuccess(c, result)
}

func AssetStorageSummary(c *gin.Context) {
	result, err := model.SpaceStorage(c.GetInt("id"), teamIdOf(c))
	if err != nil {
		respondModelError(c, err, "查询空间用量失败")
		return
	}
	common.ApiSuccess(c, result)
}

func AdminStorageReconciliation(c *gin.Context) {
	page := parsePageInfo(c)
	if n := queryInt(c, "page_size", 0); n > 0 {
		page.PageSize = n
	}
	result, err := model.StorageIncidents(page, common.GetTimestamp())
	if err != nil {
		respondModelError(c, err, "查询文件异常失败")
		return
	}
	common.ApiSuccess(c, result)
}
