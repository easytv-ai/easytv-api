package controller

import (
	"easytv-api/common"
	"easytv-api/service"
	"github.com/gin-gonic/gin"
)

func SubjectAnalysisQuote(c *gin.Context) {
	price, err := service.QuoteSubjectAnalysis(c.GetInt("id"), teamIdOf(c), c.Query("mode") == "script")
	if err != nil {
		common.ApiErrorMsg(c, err.Error())
		return
	}
	common.ApiSuccess(c, price)
}

func DescribeSubject(c *gin.Context) { analyzeSubject(c, true) }
func ExtractSubjects(c *gin.Context) { analyzeSubject(c, false) }

func analyzeSubject(c *gin.Context, describe bool) {
	var req service.SubjectAnalysisRequest
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiErrorMsg(c, "无效的参数")
		return
	}
	data, err := service.AnalyzeSubject(c.GetInt("id"), teamIdOf(c), req, describe)
	if err != nil {
		common.ApiErrorMsg(c, err.Error())
		return
	}
	common.ApiSuccess(c, data)
}
