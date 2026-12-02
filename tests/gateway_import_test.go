package tests

import (
	"bytes"
	"net/http/httptest"
	"testing"

	"easytv-api/controller"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
)

// TestImportGatewayReprice reprice=true 时覆盖已有模型单价/单位/分档；默认不覆盖。
func TestImportGatewayReprice(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := `{"models":[{"model":"kling-v1","type":"video","unit":"second","points_per_unit":10,"price_factors":"{\"resolution\":{\"720P\":1}}"}],"reprice":true}`

	mock := initMockDB(t)
	mock.ExpectQuery("SELECT .* FROM `model_price`").WillReturnRows(
		sqlmock.NewRows([]string{"id", "model", "type", "label", "unit", "points_per_unit", "member_points_per_unit", "status", "price_factors"}).
			AddRow(1, "kling-v1", "video", "可灵", "second", 22, 0, 1, ""),
	)
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE").WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/admin/gateway/models/import", bytes.NewBufferString(body))
	c.Request.Header.Set("Content-Type", "application/json")
	controller.AdminImportGatewayModels(c)
	if w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte(`"updated":1`)) {
		t.Fatalf("reprice import resp = %s", w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("reprice should update existing price: %v", err)
	}
}

// TestImportGatewayNoReprice 默认 reprice=false 不写单价（只补空字段时无 UPDATE）。
func TestImportGatewayNoReprice(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := `{"models":[{"model":"kling-v1","type":"video","unit":"second","points_per_unit":10}]}`

	mock := initMockDB(t)
	mock.ExpectQuery("SELECT .* FROM `model_price`").WillReturnRows(
		sqlmock.NewRows([]string{"id", "model", "type", "label", "unit", "points_per_unit", "member_points_per_unit", "status", "price_factors"}).
			AddRow(1, "kling-v1", "video", "可灵", "second", 22, 0, 1, ""),
	)
	// 已有行 type/unit/label/resolutions/factors 均无需变更 → 不应有 UPDATE。

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/admin/gateway/models/import", bytes.NewBufferString(body))
	c.Request.Header.Set("Content-Type", "application/json")
	controller.AdminImportGatewayModels(c)
	if w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte(`"updated":1`)) {
		t.Fatalf("no-reprice import resp = %s", w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("no-reprice must not update price: %v", err)
	}
}
