package tests

import (
	"bytes"
	"net/http/httptest"
	"testing"

	"easytv-api/controller"
	"easytv-api/model"
	"easytv-api/setting"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func TestAdminGatewaySyncIntervals(t *testing.T) {
	mock := initMockDB(t)
	const key = setting.KeyGatewaySyncIntervals
	before, _ := model.CachedSetting(key)
	defer model.SetSettingCache(key, before)
	model.SetSettingCache(key, "invalid")
	r := gin.New()
	r.GET("/sync", controller.AdminGetGatewaySyncIntervals)
	r.PUT("/sync", controller.AdminUpdateGatewaySyncIntervals)
	check := func(price, params float64) {
		t.Helper()
		code, resp := do(t, r, "GET", "/sync", "", nil)
		data, _ := resp["data"].(map[string]any)
		if code != 200 || resp["success"] != true || data["price_minutes"] != price || data["params_minutes"] != params {
			t.Fatalf("intervals: %v", resp)
		}
	}
	check(5, 60)
	for _, body := range []string{
		`{"price_minutes":2}`,
		`{"price_minutes":1.5,"params_minutes":60}`,
		`{"price_minutes":0,"params_minutes":60}`,
		`{"price_minutes":1,"params_minutes":1441}`,
	} {
		if _, resp := do(t, r, "PUT", "/sync", body, nil); resp["success"] != false {
			t.Fatalf("accepted %s: %v", body, resp)
		}
	}
	check(5, 60)
	const body = `{"price_minutes":1,"params_minutes":1440}`
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE .setting. SET .value.=[?] WHERE .key. = [?]").
		WithArgs(body, key).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	if _, resp := do(t, r, "PUT", "/sync", body, nil); resp["success"] != true {
		t.Fatalf("save: %v", resp)
	}
	check(1, 1440)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAdminEnableAllAutoPrices(t *testing.T) {
	mock := initMockDB(t)
	r := gin.New()
	r.GET("/summary", controller.AdminGetAutoPriceSummary)
	r.POST("/enable", controller.AdminEnableAllAutoPrices)
	const scope = " WHERE auto_price IS NULL OR auto_price = [?]$"
	mock.ExpectQuery("SELECT COUNT.*COUNT.*points_per_unit = 0.* FROM .model_price." + scope).
		WithArgs(false).WillReturnRows(sqlmock.NewRows([]string{"total", "manual", "free"}).AddRow(105, 85, 2))
	code, resp := do(t, r, "GET", "/summary", "", nil)
	data, _ := resp["data"].(map[string]any)
	if code != 200 || resp["success"] != true || data["total"] != 105.0 || data["manual"] != 85.0 || data["free"] != 2.0 {
		t.Fatalf("summary: %v", resp)
	}
	// 一次全表条件更新，不受分页或启停状态影响，重复开启不修改已有记录。
	for _, n := range []int64{105, 0} {
		mock.ExpectBegin()
		mock.ExpectExec("UPDATE .model_price. SET .auto_price.=[?],.updated_at.=[?]"+scope).
			WithArgs(true, sqlmock.AnyArg(), false).WillReturnResult(sqlmock.NewResult(0, n))
		mock.ExpectCommit()
		code, resp = do(t, r, "POST", "/enable", "{}", nil)
		data, _ = resp["data"].(map[string]any)
		if code != 200 || resp["success"] != true || data["enabled"] != float64(n) {
			t.Fatalf("enable: %v", resp)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAdminEnableAllAutoParams(t *testing.T) {
	mock := initMockDB(t)
	r := gin.New()
	r.GET("/summary", controller.AdminGetAutoParamsSummary)
	r.POST("/enable", controller.AdminEnableAllAutoParams)
	mock.ExpectQuery("SELECT count.* FROM .model_price. WHERE auto_params = [?]$").
		WithArgs(false).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(36))
	code, resp := do(t, r, "GET", "/summary", "", nil)
	data, _ := resp["data"].(map[string]any)
	if code != 200 || data["total"] != 36.0 {
		t.Fatal(resp)
	}
	for _, n := range []int64{36, 0} {
		mock.ExpectBegin()
		mock.ExpectExec("UPDATE .model_price. SET .auto_params.=[?],.updated_at.=[?] WHERE auto_params = [?]$").
			WithArgs(true, sqlmock.AnyArg(), false).WillReturnResult(sqlmock.NewResult(0, n))
		mock.ExpectCommit()
		code, resp = do(t, r, "POST", "/enable", "{}", nil)
		data, _ = resp["data"].(map[string]any)
		if code != 200 || data["enabled"] != float64(n) {
			t.Fatal(resp)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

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
			fromGateway := tc.path == "/admin/gateway/models/import"
			if fromGateway {
				expectEmptyModelQuery(mock)
			}
			var inserted *model.ModelPrice
			if err := model.DB.Callback().Create().Before("gorm:create").Register("test:import_defaults", func(tx *gorm.DB) {
				inserted, _ = tx.Statement.Dest.(*model.ModelPrice)
			}); err != nil {
				t.Fatal(err)
			}
			mock.ExpectBegin()
			mock.ExpectExec("INSERT INTO `model_price`").WillReturnResult(sqlmock.NewResult(1, 1))
			mock.ExpectCommit()

			code, resp := do(t, r, "POST", tc.path, tc.body, nil)
			if code != 200 || resp["success"] != true {
				t.Fatalf("code=%d resp=%v", code, resp)
			}
			if inserted == nil || inserted.AutoPrice == nil || *inserted.AutoPrice != fromGateway || inserted.AutoParams != fromGateway {
				t.Fatalf("自动调价和自动同步参数的默认值不符合创建方式 %s", tc.path)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestGatewayImportRejectsUnpricedVideoOptions(t *testing.T) {
	mock := initMockDB(t)
	r := gin.New()
	r.POST("/import", controller.AdminImportGatewayModels)
	mock.ExpectQuery("SELECT .* FROM .model_price.").WillReturnRows(
		sqlmock.NewRows([]string{"id", "model", "type", "label", "unit", "resolutions"}).
			AddRow(1, "old-video", "video", "旧模型", "second", "2K,768P"))
	const body = `{"models":[
		{"model":"old-video","type":"video","unit":"second","resolutions":"480P,768P","price_factors":"{\"resolution\":{\"480P\":1,\"768P\":1.5}}"},
		{"model":"new-video","type":"video","unit":"second","points_per_unit":7,"resolutions":"2K,768P","price_factors":"{\"resolution\":{\"480P\":1,\"768P\":1.5}}"}
	]}`
	code, resp := do(t, r, "POST", "/import", body, nil)
	data, _ := resp["data"].(map[string]any)
	if code != 200 || data["skipped"] != 2.0 || data["created"] != 0.0 || data["updated"] != 0.0 {
		t.Fatal(resp)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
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
	mock.ExpectExec("UPDATE .*auto_price. IS NULL.*COALESCE").
		WithArgs(10, `{"resolution":{"720P":1}}`, "second", sqlmock.AnyArg(), 1, "kling-v1", 22, "video", "second", "", "").
		WillReturnResult(sqlmock.NewResult(0, 1))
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
				mock.ExpectExec("UPDATE .*auto_price. IS NULL.*COALESCE").
					WithArgs(`{"resolution":{"720P":2}}`, sqlmock.AnyArg(), 1, "kling-v1", 0, "video", "second", tc.stored, "").
					WillReturnResult(sqlmock.NewResult(0, 0))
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
