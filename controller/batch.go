package controller

import (
	"errors"

	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/service"

	"github.com/gin-gonic/gin"
)

// ===== 服务端批量生成（API.md 13）=====

// CreateMyCanvasBatch POST /user/canvas/:id/batch
func CreateMyCanvasBatch(c *gin.Context) {
	userId := c.GetInt("id")
	cv, ok := writableCanvas(c, userId, paramInt(c, "id"))
	if !ok {
		return
	}
	var req service.BatchRequest
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiErrorMsg(c, "无效的参数")
		return
	}
	teamId, err := service.ResolveTaskTeam(userId, teamIdOf(c), cv.ProjectId)
	if err != nil {
		respondModelError(c, err, "查询项目失败")
		return
	}
	b, err := service.CreateBatch(userId, teamId, cv, req)
	if err != nil {
		if respondSpaceError(c, err) {
			return
		}
		common.ApiErrorMsg(c, err.Error())
		return
	}
	common.ApiSuccess(c, b)
}

// GetMyCanvasBatch GET /user/canvas/:id/batch：画布最近一个批次（含条目）；没有返回 data=null。
// 团队画布按 CanvasAccess 放行。批次仍属于提交它的那个用户。
func GetMyCanvasBatch(c *gin.Context) {
	userId := c.GetInt("id")
	cv, _, err := service.CanvasAccess(userId, paramInt(c, "id"))
	if err != nil {
		respondModelError(c, err, "查询画布失败")
		return
	}
	b, err := model.GetLatestBatchByCanvas(userId, cv.Id)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			common.ApiSuccess(c, nil)
			return
		}
		respondModelError(c, err, "查询失败")
		return
	}
	common.ApiSuccess(c, service.BatchView(b))
}

// BatchAction POST /user/batch/:id/:action（pause / resume / cancel / retry-failed）
func BatchAction(c *gin.Context) {
	userId := c.GetInt("id")
	b, err := model.GetUserBatch(userId, paramInt(c, "id"))
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	switch c.Param("action") {
	case "browser-frame":
		var body service.BrowserFrameResult
		if common.DecodeJson(c.Request.Body, &body) != nil {
			common.ApiErrorMsg(c, "无效的首帧参数")
			return
		}
		if _, ok := writableCanvas(c, userId, b.CanvasId); !ok {
			return
		}
		err = service.AcceptBrowserFrame(b, body)
	case "pause":
		err = service.PauseBatch(b)
	case "resume":
		if b.RemakeStage != "" && c.Request.ContentLength > 0 {
			var body struct {
				ApprovedPoints *int `json:"approved_points"`
			}
			if common.DecodeJson(c.Request.Body, &body) != nil {
				common.ApiErrorMsg(c, "无效的预算")
				return
			}
			if body.ApprovedPoints != nil {
				err = service.ApproveRemakeBudget(b, *body.ApprovedPoints)
				break
			}
		}
		err = service.ResumeBatch(b)
	case "cancel":
		err = service.CancelBatch(b)
	case "stop-pending":
		err = model.StopPendingBatch(b.Id)
	case "retry-failed":
		_, err = service.RetryFailedBatch(b)
	default:
		common.ApiErrorMsg(c, "不支持的操作")
		return
	}
	if err != nil {
		common.ApiErrorMsg(c, err.Error())
		return
	}
	fresh, _ := model.GetUserBatch(userId, b.Id)
	common.ApiSuccess(c, service.BatchView(fresh))
}
