package tests

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"easytv-api/model"
	"easytv-api/service"
	"easytv-api/service/providers"

	"github.com/DATA-DOG/go-sqlmock"
)

// TestGatewayExpressionToTaskPoints 链路：网关 v2 表达式 → fetch-models 建议积分/分档 → 任务估价。
// 720P 5 秒 = 15×5=75；1080P 5 秒 = 15×2×5=150；带参考视频再 ×1.2。
func TestGatewayExpressionToTaskPoints(t *testing.T) {
	mock := initMockDB(t)
	model.SetSettingCache("EasyAIPricingUsdRate", "7.3")
	model.SetSettingCache("EasyAIPricingPartnerDiscount", "1")
	t.Cleanup(func() {
		model.SetSettingCache("EasyAIPricingUsdRate", "")
		model.SetSettingCache("EasyAIPricingPartnerDiscount", "")
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/pricing" {
			w.WriteHeader(404)
			return
		}
		_, _ = w.Write([]byte(`{"success":true,"group_ratio":{"default":1},"usable_group":{"default":"default"},"data":[
			{"model_name":"wan3.0-video","category":"Video","quota_type":0,"billing_mode":"tiered_expr",
			 "billing_expr":"v2:tier(\"per_second\", seconds * ((resolution(\"480p\") ? resolution_ratio(\"480p\", 1) : ((resolution(\"720p\") ? resolution_ratio(\"720p\", 2) : ((resolution(\"1080p\") ? resolution_ratio(\"1080p\", 4) : (1))))))) * 300000 * (has_video_input() ? 1.2 : 1))",
			 "supported_endpoint_types":["api-video"]}
		]}`))
	}))
	defer srv.Close()
	mock.ExpectQuery("SELECT .* FROM `model_price`").WillReturnRows(sqlmock.NewRows([]string{"id", "model"}))

	models, err := providers.FetchGatewayModels(srv.URL, "sk-test")
	if err != nil || len(models) != 1 {
		t.Fatalf("fetch: %v %d", err, len(models))
	}
	gm := models[0]
	if gm.SuggestPoints != 15 || gm.Unit != model.PriceUnitSecond {
		t.Fatalf("suggest = %d unit = %s, want 15/second", gm.SuggestPoints, gm.Unit)
	}

	row := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"id", "model", "type", "label", "unit", "points_per_unit", "member_points_per_unit", "status", "price_factors"}).
			AddRow(1, gm.Model, gm.Type, "万相", gm.Unit, gm.SuggestPoints, 0, 1, gm.PriceFactors)
	}
	expect := func(params, inputs string, want int) {
		t.Helper()
		mock.ExpectQuery("SELECT .* FROM `model_price` WHERE model = \\?").WillReturnRows(row())
		points, _, err := service.EstimateTaskPointsWithInputs("video", gm.Model, params, inputs, false)
		if err != nil || points != want {
			t.Fatalf("params=%s inputs=%s points=%d want=%d err=%v", params, inputs, points, want, err)
		}
	}
	expect(`{"duration":5,"resolution":"720p"}`, `[]`, 75)
	expect(`{"duration":5,"resolution":"1080p"}`, `[]`, 150)
	expect(`{"duration":5,"resolution":"720p"}`, `[{"asset_id":1,"role":"reference_video"}]`, 90)
}
