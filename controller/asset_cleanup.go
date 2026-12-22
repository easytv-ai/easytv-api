package controller

import (
	"strconv"
	"strings"

	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/service"
	"github.com/gin-gonic/gin"
)

func PreviewAssetCleanup(c *gin.Context) {
	filters := model.AssetCleanupFilters(strings.Split(c.Query("filters"), ","))
	beforeID, err := strconv.Atoi(c.DefaultQuery("before_id", "0"))
	if err != nil || beforeID < 0 || !filters.Valid() {
		common.ApiErrorMsg(c, "请指定有效的清理范围和游标")
		return
	}
	if teamPermissionOf(c) == model.TeamPermViewer {
		respondModelError(c, model.ErrNotFound, "无权清理资产")
		return
	}
	result, err := model.PreviewAssetCleanup(c.Request.Context(), c.GetInt("id"), teamIdOf(c), filters, beforeID)
	if err != nil {
		respondModelError(c, err, "获取清理预览失败")
		return
	}
	common.ApiSuccess(c, result)
}

func ConfirmAssetCleanup(c *gin.Context) {
	var req struct {
		Filters    model.AssetCleanupFilters `json:"filters"`
		IDs        []int                     `json:"ids"`
		PurgeFiles bool                      `json:"purge_files"`
	}
	if c.ShouldBindJSON(&req) != nil || !req.Filters.Valid() || len(req.IDs) == 0 ||
		len(req.IDs) > model.AssetRemovalLimit || len(normalizeAssetIds(req.IDs)) != len(req.IDs) {
		common.ApiErrorMsg(c, "请指定清理范围并选择 1 至 100 条不同的记录")
		return
	}
	result, err := service.ConfirmAssetCleanup(c.Request.Context(), c.GetInt("id"), teamIdOf(c), req.Filters, req.IDs, req.PurgeFiles)
	if err != nil {
		respondModelError(c, err, "清理资产记录失败")
		return
	}
	common.ApiSuccess(c, result)
}
