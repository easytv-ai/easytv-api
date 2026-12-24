package providers

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"easytv-api/model"
	"easytv-api/setting"

	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

func TestGatewayPriceChanges(t *testing.T) {
	const manual = `{"manual":true,"resolution":{"1080P":3}}`
	const tiers = `{"resolution":{"1080P":2}}`
	for _, tc := range []struct {
		name                   string
		auto                   *bool
		stored, suggested      int
		oldFactors, newFactors string
		want                   map[string]any
	}{
		{"legacy match", nil, 10, 10, "", "", map[string]any{"auto_price": true}},
		{"legacy mismatch", nil, 12, 10, "", "", map[string]any{"auto_price": false}},
		{"legacy free", nil, 0, 10, "", "", map[string]any{"auto_price": false}},
		{"manual base", new(false), 10, 12, "", tiers, map[string]any{"price_factors": tiers}},
		{"raise with tiers", new(true), 10, 12, "", tiers, map[string]any{"points_per_unit": 12, "price_factors": tiers}},
		{"drop with manual tiers", new(true), 12, 8, manual, tiers, map[string]any{"points_per_unit": 8}},
		{"unchanged", new(true), 12, 12, tiers, tiers, map[string]any{}},
		{"unpriced", new(true), 12, 0, "", tiers, nil},
		{"broken tiers", new(true), 12, 16, "", `{"audio_output_ratio":-1}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			price := &model.ModelPrice{AutoPrice: tc.auto, PointsPerUnit: tc.stored, PriceFactors: tc.oldFactors, MemberPointsPerUnit: 5, PromoPointsPerUnit: 3}
			got := gatewayPriceChanges(price, GatewayModel{SuggestPoints: tc.suggested, PriceFactors: tc.newFactors})
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRefreshGatewayPrices(t *testing.T) {
	setupExpressionPricingSettings(t)
	sqlDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	db, err := gorm.Open(mysql.New(mysql.Config{Conn: sqlDB, SkipInitializeWithVersion: true}), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer model.SwapDBForTest(model.DB)
	model.SwapDBForTest(db)
	var updates int
	if err := db.Callback().Update().Before("gorm:begin_transaction").Register("test:count_updates", func(*gorm.DB) {
		updates++
	}); err != nil {
		t.Fatal(err)
	}

	const data = `[{"model_name":"m","category":"Text","quota_type":1,"model_price":0.1}]`
	for _, tc := range []struct {
		name, response string
		auto           *bool
		want           int
	}{
		{"first comparison", `{"success":true,"data":` + data + `}`, nil, 0},
		{"price up", `{"success":true,"pricing_group":"pro","group_ratio":{"pro":2},"data":` + data + `}`, new(true), 37},
		{"public discount", `{"success":true,"data":[{"model_name":"m","quota_type":1,"model_price":0.1,"model_discount":0.4}]}`, new(true), 8},
		{"price down", `{"success":true,"data":[{"model_name":"m","quota_type":1,"model_price":0.02}]}`, new(true), 4},
		{"failure with data", `{"success":false,"data":[{"model_name":"m","quota_type":1,"model_price":1}]}`, new(true), 0},
		{"malformed", `{`, new(true), 0},
		{"missing", `{"success":true,"data":[{"model_name":"x","quota_type":1,"model_price":1}]}`, new(true), 0},
		{"duplicate", `{"success":true,"data":[{"model_name":"m","quota_type":1,"model_price":1},{"model_name":"m","quota_type":1,"model_price":2}]}`, new(true), 0},
		{"unit mismatch", `{"success":true,"data":[{"model_name":"m","quota_type":2,"model_ratio":2}]}`, new(true), 0},
		{"missing expression", `{"success":true,"data":[{"model_name":"m","billing_mode":"tiered_expr","quota_type":1,"model_price":1}]}`, new(true), 0},
		{"invalid expression", `{"success":true,"data":[{"model_name":"m","billing_mode":"tiered_expr","billing_expr":"v2:invalid(","quota_type":1,"model_price":1}]}`, new(true), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/pricing" || r.Header.Get("Authorization") != "" {
					t.Errorf("unexpected request: %s", r.URL.Path)
				}
				fmt.Fprint(w, tc.response)
			}))
			defer srv.Close()
			for k, v := range map[string]string{
				setting.EasyAPIGatewayEnabled: "true", setting.EasyAPIGatewayKey: "test",
				setting.EasyAPIGatewayBaseUrl: srv.URL, setting.EasyAPIGatewayPricingBaseUrl: srv.URL, setting.EasyAPIGatewayPricingPath: "/pricing",
			} {
				model.SetSettingCache(k, v)
				t.Cleanup(func() { model.SetSettingCache(k, "") })
			}
			mock.ExpectQuery("SELECT .* FROM .model_price.").WillReturnRows(sqlmock.NewRows([]string{"id", "model", "type", "unit", "points_per_unit", "auto_price"}).AddRow(1, "m", "text", "call", 19, tc.auto))
			if tc.auto == nil {
				mock.ExpectBegin()
				mock.ExpectExec("UPDATE .model_price. SET .auto_price.=.*,.* WHERE .*auto_price. IS NULL.*points_per_unit.*COALESCE").
					WithArgs(true, sqlmock.AnyArg(), 1, "m", 19, "text", "call", "").WillReturnResult(sqlmock.NewResult(0, 1))
				mock.ExpectCommit()
			} else if tc.want > 0 {
				mock.ExpectBegin()
				mock.ExpectExec("UPDATE .model_price. SET .points_per_unit.=.*,.* WHERE .*auto_price.*points_per_unit.*COALESCE").
					WithArgs(tc.want, sqlmock.AnyArg(), true, 1, "m", 19, "text", "call", "").WillReturnResult(sqlmock.NewResult(0, 1))
				mock.ExpectCommit()
			}
			updates = 0
			RefreshGatewayPrices()
			if tc.auto != nil && tc.want == 0 && updates != 0 {
				t.Fatal("unreliable quote triggered a write")
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestGatewayPriceChangesRejectUnpricedResolution(t *testing.T) {
	p := &model.ModelPrice{Model: "test", Type: "video", Unit: "second", AutoPrice: new(true), PointsPerUnit: 7, Resolutions: "480P,768P", PriceFactors: `{"resolution":{"480P":1,"768P":1.5}}`}
	if ResolutionsPriced(p, "768P,2K") || !ResolutionsPriced(p, "480p,768P") {
		t.Fatal("分辨率与定价不一致")
	}
	q := GatewayModel{Type: "video", Unit: "second", SuggestPoints: 10, PriceFactors: `{"resolution":{"2K":2,"768P":1}}`}
	if fields := gatewayPriceChanges(p, q); len(fields) > 0 {
		t.Fatal(fields)
	}
}

func TestSupplementImagePrices(t *testing.T) {
	setupExpressionPricingSettings(t)
	primary := &gatewayPricingResp{Data: []gatewayPricingModel{{Model: "gpt-image-2", Category: "Image", ModelRatio: 2.5, CompletionRatio: 6, ModelDiscount: new(.75)}}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.URL.Path != "/pricing" || r.URL.RawQuery != "" {
			t.Error("expected anonymous pricing only")
		}
		fmt.Fprint(w, `{"success":true,"pricing_group":"default","group_ratio":{"default":1},"data":[
			{"model_name":"gpt-image-2","model_ratio":999},
			{"model_name":"another-image","category":"Image","model_price":123},
			{"model_name":"gpt-image-2.5-flare","category":"Image","billing_mode":"tiered_expr","billing_expr":"tier(\"base\", p * 5.03003003 + c * 30.03003 + img * 7.98798799)","model_discount":0.85},
			{"model_name":"gpt-image-2.5-sunburst","category":"Image","billing_mode":"tiered_expr","billing_expr":"tier(\"base\",p*5.03003003+c*30.03003+img*7.98798799)","model_discount":0.85},
			{"model_name":"gemini-3.1-flash-image","category":"Image","billing_mode":"tiered_expr","billing_expr":"tier(\"base\",p*0.514925373134+c*3.089552238806+img_o*61.791044776119)"},
			{"model_name":"gemini-3.1-flash-lite-image","category":"Image","billing_mode":"tiered_expr","billing_expr":"tier(\"base\",p*0.25671641791+c*1.544776119403+img_o*30.89552238806)"}
		]}`)
	}))
	defer srv.Close()
	supplementImagePrices(primary, srv.URL)
	if len(primary.Data) != 5 {
		t.Fatalf("unexpected catalog: %+v", primary.Data)
	}
	want := []int{8, 3, 3, 13, 7}
	yuan := []float64{.2912, .0849, .0849, .5056, .2528}
	for i, m := range primary.Data {
		ratio := 2.0
		if i == 0 {
			ratio = 1
		}
		q := buildGatewayModel(m, ratio, true)
		if q.SuggestPoints != want[i] || q.PriceYuan != yuan[i] || q.Unit != "image" || q.Warning != "" {
			t.Fatalf("%s: %+v", m.Model, q)
		}
		price := &model.ModelPrice{Type: "image", Unit: "image", AutoPrice: new(true), PointsPerUnit: 99, PriceFactors: `{"manual":true,"image_quality":{"high":3}}`}
		if fields := gatewayPriceChanges(price, q); !reflect.DeepEqual(fields, map[string]any{"points_per_unit": want[i]}) {
			t.Fatal(fields)
		}
	}
}

func TestImageSupplementUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	primary := &gatewayPricingResp{Data: []gatewayPricingModel{{Model: "minimax-h3"}}}
	supplementImagePrices(primary, srv.URL)
	if len(primary.Data) != 1 || primary.Data[0].Model != "minimax-h3" {
		t.Fatal(primary.Data)
	}
}
