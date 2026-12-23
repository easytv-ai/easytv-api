package tests

import (
	"bytes"
	"net/http/httptest"
	"testing"

	"easytv-api/controller"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
)

func TestAdminAddsFirstModelPrice(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/admin/model-price", controller.AdminCreateModelPrice)
	r.POST("/admin/gateway/models/import", controller.AdminImportGatewayModels)
	const price = `{"model":"example-video","type":"video","unit":"second","points_per_unit":10}`
	for _, tc := range []struct{ path, body string }{
		{"/admin/model-price", price},
		{"/admin/gateway/models/import", `{"models":[` + price + `]}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			mock := initMockDB(t)
			if tc.path == "/admin/gateway/models/import" {
				expectEmptyModelQuery(mock)
			}
			mock.ExpectBegin()
			mock.ExpectExec("INSERT INTO `model_price`").WillReturnResult(sqlmock.NewResult(1, 1))
			mock.ExpectCommit()

			code, resp := do(t, r, "POST", tc.path, tc.body, nil)
			if code != 200 || resp["success"] != true {
				t.Fatalf("code=%d resp=%v", code, resp)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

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
	mock.ExpectExec("UPDATE .*COALESCE").WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), 1, "").WillReturnResult(sqlmock.NewResult(0, 1))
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

func TestImportGatewayFactorGuards(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/admin/gateway/models/import", controller.AdminImportGatewayModels)
	const gateway = `{"models":[{"model":"kling-v1","type":"video","unit":"second","price_factors":"{\"resolution\":{\"720P\":2}}"}]}`
	const invalid = `{"models":[{"model":"kling-v1","type":"video","unit":"second","price_factors":"{\"resolution\":{\"720P\":-1}}"}]}`
	for _, tc := range []struct {
		name, stored, body string
		stale              bool
		skipped            float64
	}{
		{"manual", `{"manual":true,"resolution":{"720P":3}}`, gateway, false, 0},
		{"invalid", "", invalid, false, 1},
		{"changed while importing", "{}", gateway, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := initMockDB(t)
			mock.ExpectQuery("SELECT .* FROM `model_price`").WillReturnRows(
				sqlmock.NewRows([]string{"id", "model", "type", "label", "unit", "price_factors"}).
					AddRow(1, "kling-v1", "video", "可灵", "second", tc.stored),
			)
			if tc.stale {
				mock.ExpectBegin()
				mock.ExpectExec("UPDATE .*COALESCE").WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), 1, tc.stored).WillReturnResult(sqlmock.NewResult(0, 0))
				mock.ExpectCommit()
			}
			code, resp := do(t, r, "POST", "/admin/gateway/models/import", tc.body, nil)
			if code != 200 || resp["success"] != true {
				t.Fatalf("code=%d resp=%v", code, resp)
			}
			data := resp["data"].(map[string]any)
			if data["skipped"] != tc.skipped || data["updated"] != 1-tc.skipped {
				t.Fatalf("unexpected counters: %v", data)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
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
