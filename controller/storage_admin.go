package controller

import (
	"errors"

	"easytv-api/common"
	"easytv-api/constant"
	"easytv-api/model"
	"easytv-api/service"
	"github.com/gin-gonic/gin"
)

func AdminStorageOverview(c *gin.Context) {
	days := queryInt(c, "days", 0)
	if c.Query("days") == "" {
		days = 30
	}
	userID, teamID := queryInt(c, "user_id", -1), queryInt(c, "team_id", -1)
	if c.Query("user_id") == "" {
		userID = 0
	}
	if c.Query("team_id") == "" {
		teamID = 0
	}
	if (days != 7 && days != 30 && days != 90) || userID < 0 || teamID < 0 || (userID > 0 && teamID > 0) {
		common.ApiErrorMsg(c, "统计范围无效")
		return
	}
	report, err := model.StorageOverview(c.Request.Context(), days, userID, teamID)
	if err != nil {
		respondModelError(c, err, "查询存储总览失败")
		return
	}
	common.ApiSuccess(c, report)
}

func AdminStorageAssetRefs(c *gin.Context) {
	id := paramInt(c, "id")
	if id == 0 {
		common.ApiErrorMsg(c, "资产编号无效")
		return
	}
	rows, total, err := model.StorageAssetRefs(c.Request.Context(), id, parsePageInfo(c))
	if err != nil {
		respondModelError(c, err, "查询引用失败")
		return
	}
	pagedResponse(c, rows, total)
}

func retentionResponse(c *gin.Context, policy model.RetentionPolicy) {
	common.ApiSuccess(c, gin.H{
		"policy":                        policy,
		"auto_after":                    policy.AutoAfter,
		"queue_consumer_available":      service.QueueConsumerAvailable(),
		"automatic_available":           service.AutomaticRecycleEnabled() && model.StorageTrackingEnabled(model.DB),
		"purge_disabled":                common.GetEnvOrDefaultBool("ASSET_PURGE_DISABLED", false),
		"manual_project_purge_disabled": model.ManualProjectPurgePaused(),
	})
}

func AdminRetentionPolicy(c *gin.Context) {
	policy, err := model.ReadRetentionPolicy()
	if err != nil {
		respondModelError(c, err, "读取保留规则失败")
		return
	}
	retentionResponse(c, policy)
}

func AdminUpdateRetentionPolicy(c *gin.Context) {
	var req model.RetentionPolicy
	if err := c.ShouldBindJSON(&req); err != nil {
		common.ApiErrorMsg(c, "无效的保留规则")
		return
	}
	before, err := model.ReadRetentionPolicy()
	if err != nil {
		respondModelError(c, err, "读取保留规则失败")
		return
	}
	if before.Revision != req.Revision {
		common.ApiErrorMsg(c, model.ErrRetentionConflict.Error())
		return
	}
	after, err := model.SaveRetentionPolicy(req, c.GetInt("id"))
	switch {
	case errors.Is(err, model.ErrRetentionConflict):
		common.ApiErrorMsg(c, model.ErrRetentionConflict.Error())
		return
	case errors.Is(err, model.ErrRetentionInvalid):
		common.ApiErrorMsg(c, model.ErrRetentionInvalid.Error())
		return
	case err != nil:
		respondModelError(c, err, "保存保留规则失败")
		return
	}
	model.RecordSimpleAudit(c, model.AuditCategoryOperation, "asset.retention_policy", "修改素材保留规则", gin.H{
		"before": before, "after": after,
	})
	c.Set(string(constant.ContextKeyAuditLogged), true)
	retentionResponse(c, after)
}

func AdminCleanupPreview(c *gin.Context) {
	result, err := model.PreviewRetention(c.Request.Context())
	if err != nil {
		respondModelError(c, err, "清理试算失败")
		return
	}
	common.ApiSuccess(c, result)
}

func AdminLegacyMigration(c *gin.Context) {
	status, err := model.ReadLegacyMigration(c.Request.Context(), c.GetInt("role") == constant.RoleRootUser)
	if err != nil {
		respondModelError(c, err, "读取历史数据迁移状态失败")
		return
	}
	common.ApiSuccess(c, status)
}

func migrationResponse(c *gin.Context, report model.LegacyReport, err error) {
	switch err {
	case nil:
		common.ApiSuccess(c, report)
	case model.ErrLegacyChanged, model.ErrLegacyPage, model.ErrLegacyEnabled, model.ErrLegacyEmpty, model.ErrRetentionConflict:
		common.ApiErrorMsg(c, err.Error())
	default:
		respondModelError(c, err, "历史数据核验未完成，请刷新后重试")
	}
}

func AdminPreviewLegacyMigration(c *gin.Context) {
	var cursor model.LegacyCursor
	if err := c.ShouldBindJSON(&cursor); err != nil {
		common.ApiErrorMsg(c, model.ErrLegacyPage.Error())
		return
	}
	report, err := model.PreviewLegacyMigration(c.Request.Context(), cursor)
	migrationResponse(c, report, err)
}

func AdminConfirmLegacyMigration(c *gin.Context) {
	var req struct {
		model.LegacyCursor
		Revision string `json:"revision"`
		Confirm  bool   `json:"confirm"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || !req.Confirm {
		common.ApiErrorMsg(c, model.ErrLegacyPage.Error())
		return
	}
	actor := model.AuditLog{
		UserId: c.GetInt("id"), ActorRole: c.GetInt("role"), Username: trimLimit(c.GetString("username"), 64),
		Ip: c.ClientIP(), Method: c.Request.Method, Route: c.FullPath(), RequestId: c.GetString(common.RequestIdKey),
		UserAgent: trimLimit(c.Request.UserAgent(), 512),
	}
	report, err := model.ConfirmLegacyMigration(c.Request.Context(), req.LegacyCursor, req.Revision, actor)
	if err == nil {
		c.Set(string(constant.ContextKeyAuditLogged), true)
	}
	migrationResponse(c, report, err)
}
