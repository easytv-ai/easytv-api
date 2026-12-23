package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"easytv-api/service"

	"github.com/gin-gonic/gin"
)

func TestInitDirectUploadRequiresOSS(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prev := service.DefaultStorage
	service.DefaultStorage = &recordingStorage{}
	t.Cleanup(func() { service.DefaultStorage = prev })

	r := gin.New()
	r.POST("/user/asset/upload/init", func(c *gin.Context) { c.Set("id", 1) }, InitDirectUpload)
	req := httptest.NewRequest(http.MethodPost, "/user/asset/upload/init", strings.NewReader(`{"filename":"a.mp4","size":40000000,"mime":"video/mp4"}`))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	var resp struct {
		Success bool            `json:"success"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || resp.Success || !strings.Contains(resp.Message, "分片直传") {
		t.Fatalf("应提示当前存储不支持直传，得到 %s", rec.Body.String())
	}
	if !strings.Contains(string(resp.Data), "direct_unavailable") {
		t.Fatalf("应带 reason=direct_unavailable，得到 %s", rec.Body.String())
	}
}

func TestInitDirectUploadRejectsOversized(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prev := service.UploadDirectMaxBytes
	service.UploadDirectMaxBytes = 10 << 20
	t.Cleanup(func() { service.UploadDirectMaxBytes = prev })

	r := gin.New()
	r.POST("/user/asset/upload/init", func(c *gin.Context) { c.Set("id", 1) }, InitDirectUpload)
	req := httptest.NewRequest(http.MethodPost, "/user/asset/upload/init", strings.NewReader(`{"filename":"a.mp4","size":20971521,"mime":"video/mp4"}`))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), "文件超过大小限制") {
		t.Fatalf("超限应拒绝，得到 %s", rec.Body.String())
	}
}
