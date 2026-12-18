package controller

import (
	"easytv-api/common"
	"easytv-api/constant"
	"easytv-api/model"
	"easytv-api/service"
	"github.com/gin-gonic/gin"
	"strconv"
)

func AssetStorageSummary(c *gin.Context) {
	result, err := model.SpaceStorage(c.GetInt("id"), teamIdOf(c))
	if err != nil {
		respondModelError(c, err, "查询空间用量失败")
		return
	}
	common.ApiSuccess(c, result)
}

func AdminStorageActivity(c *gin.Context) {
	id, e1 := strconv.Atoi(c.DefaultQuery("id", "0"))
	user, e2 := strconv.Atoi(c.DefaultQuery("user_id", "0"))
	if e1 != nil || e2 != nil || id < 0 || user < 0 {
		common.ApiErrorMsg(c, "编号无效")
		return
	}
	report, err := model.StorageActivity(c.Request.Context(), parsePageInfo(c), c.Query("status"), id, user)
	if err != nil {
		respondModelError(c, err, "查询核验与清理记录失败")
		return
	}
	report.RetryEnabled = service.AutomaticRecycleEnabled() && model.StorageTrackingEnabled(model.DB)
	common.ApiSuccess(c, report)
}

func AdminRetryStorageActivity(c *gin.Context) {
	var req struct {
		Items []model.StorageRetryRequest `json:"items"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || len(req.Items) == 0 || len(req.Items) > model.MaxStorageRetries {
		common.ApiErrorMsg(c, "重试参数无效")
		return
	}
	if !service.AutomaticRecycleEnabled() || !model.StorageTrackingEnabled(model.DB) {
		common.ApiSuccess(c, gin.H{"paused": true, "queued": 0, "skipped": len(req.Items)})
		return
	}
	result, err := model.QueueStorageRetries(c.Request.Context(), req.Items)
	if err != nil {
		respondModelError(c, err, "无法提交重试，请刷新后重试")
		return
	}
	// 只审计申请的编号和结果数量，不把客户端提供的原因或文件信息写进日志。
	assets, files := []int{}, []int{}
	for _, item := range req.Items {
		if item.Status == model.FilePurgeHold {
			files = append(files, item.ID)
		} else {
			assets = append(assets, item.ID)
		}
	}
	model.RecordSimpleAudit(c, model.AuditCategoryOperation, "asset.storage_retry", "提交资产核验与清理重试", gin.H{
		"requested_asset_ids": assets, "requested_file_ids": files, "queued": result.Queued, "skipped": result.Skipped,
	})
	c.Set(string(constant.ContextKeyAuditLogged), true)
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
