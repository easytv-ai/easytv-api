package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"time"

	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/service"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

var operationID = regexp.MustCompile(`^[a-zA-Z0-9_-]{16,64}$`)

func scopedOperationID(c *gin.Context, key string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%d:%d:%s", c.GetInt("id"), teamIdOf(c), key))))
}

type aiWork func(context.Context) (any, error)

// 不带 operation_id 的旧客户端继续同步取结果。异步回调只持有已校验的参数，不持有 gin.Context。
func runAI(c *gin.Context, input any, work aiWork) {
	if limit := modelPaidLimit(c); limit != nil {
		original := work
		work = func(ctx context.Context) (any, error) {
			return original(service.WithModelPaidLimit(ctx, limit))
		}
	}
	key, async := c.GetQuery("operation_id")
	if !async {
		data, err := work(c.Request.Context())
		if err == nil {
			common.ApiSuccess(c, data)
		} else if !respondModelPayment(c, err) && !respondSpaceError(c, err) {
			common.ApiError(c, err)
		}
		return
	}
	if !operationID.MatchString(key) {
		common.ApiErrorMsg(c, "无效的请求编号")
		return
	}
	raw, err := json.Marshal([]any{c.Request.URL.Path, input})
	if err != nil {
		common.ApiErrorMsg(c, "无效的参数")
		return
	}
	op := &model.AIOperation{Id: scopedOperationID(c, key), Fingerprint: fmt.Sprintf("%x", sha256.Sum256(raw))}
	claimed, err := model.ClaimAIOperation(op)
	if err != nil {
		common.SysError("claim AI operation: " + err.Error())
		common.ApiErrorMsg(c, "无法受理请求，请检查请求编号或稍后重试")
		return
	}
	if claimed {
		go finishAI(op.Id, work)
	}
	sendAIResult(c, op, key)
}

func aiResponse(work aiWork) (response string) {
	defer func() {
		if recover() != nil {
			common.SysError("AI operation panicked")
			response = `{"success":false,"message":"任务异常中断，请先检查处理结果"}`
		}
	}()
	result, err := work(context.Background())
	payload := gin.H{"success": true, "message": "", "data": result}
	if err != nil {
		payload = gin.H{"success": false, "message": err.Error()}
		switch {
		case modelPaymentData(err) != nil:
			payload["data"] = modelPaymentData(err)
		case errors.Is(err, model.ErrNotTeamMember):
			payload["data"] = gin.H{"reason": "team_forbidden"}
		case errors.Is(err, service.ErrTeamEditionExpired):
			payload["data"] = gin.H{"reason": "team_expired"}
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return `{"success":false,"message":"无法读取结果，请先检查处理记录"}`
	}
	return string(raw)
}

func finishAI(id string, work aiWork) {
	result := aiResponse(work)
	// 数据库短暂不可用时只重试保存结果，不重跑计费逻辑。
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Second)
		}
		if err := model.FinishAIOperation(id, result); err == nil {
			return
		}
	}
	common.SysError("failed to persist AI operation " + id)
}

func sendAIResult(c *gin.Context, op *model.AIOperation, key string) {
	c.Header("Cache-Control", "no-store")
	if op.Response != "" {
		c.Data(http.StatusOK, "application/json; charset=utf-8", []byte(op.Response))
		return
	}
	if time.Since(time.Unix(op.CreatedAt, 0)) > time.Hour {
		common.ApiErrorMsg(c, "任务长时间未返回，请先检查结果和积分记录")
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "operation_id": key})
}

func GetMyAIOperation(c *gin.Context) {
	key := c.Param("key")
	if !operationID.MatchString(key) {
		common.ApiErrorMsg(c, "无效的请求编号")
		return
	}
	op, err := model.FindAIOperation(scopedOperationID(c, key))
	if errors.Is(err, gorm.ErrRecordNotFound) {
		common.ApiErrorCode(c, "未找到任务或结果已过期", "ai_operation_missing")
		return
	}
	if err != nil {
		common.ApiErrorCode(c, "暂时无法查询任务", "ai_operation_unavailable")
		return
	}
	sendAIResult(c, op, key)
}
