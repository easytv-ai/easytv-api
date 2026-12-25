package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"easytv-api/model"
	"easytv-api/service"
)

func TestTokenPriceMatrix(t *testing.T) {
	setupExpressionPricingSettings(t)
	fixed := buildGatewayModel(gatewayPricingModel{Model: "tts", Category: "audio", BillingMode: "tiered_expr", BillingExpr: `v2:tier("base",100000)`}, 1, false)
	if fixed.Unit != model.PriceUnitCall || fixed.SuggestPoints != 3 || fixed.Warning != "" {
		t.Fatal(fixed)
	}
	discount := 0.4
	item := gatewayPricingModel{Model: "chat", BillingMode: "tiered_expr", ModelDiscount: &discount, BillingExpr: `v2:len <= 32000 ? tier("base",p + c*4 + cr*0.02) : tier("long",p*2+c*8+cc*0)`}
	quote := GatewayModel{Type: model.TaskTypeText}
	if !applyTokenQuote(&quote, item, 1) || quote.Warning != "" {
		t.Fatal(quote)
	}
	q := (&model.ModelPrice{Unit: quote.Unit, TokenPricing: quote.TokenPricing}).TokenQuote()
	if q == nil || len(q.Tiers) != 2 || q.Tiers[0].Rates["p"] != 10 || q.Tiers[0].Rates["c"] != 40 || q.Tiers[0].Rates["cr"] != .2 || q.Tiers[1].Rates["c"] != 80 || quote.SuggestPoints != 3 {
		t.Fatal(quote)
	}
	if v, ok := q.Tiers[1].Rates["cc"]; !ok || v != 0 {
		t.Fatal("explicit zero lost")
	}
	if _, ok := q.Public()["expression"]; ok {
		t.Fatal("raw expression exposed")
	}
	auto, manual := true, false
	old := model.ModelPrice{Type: model.TaskTypeText, Unit: model.PriceUnitCall, PointsPerUnit: 1, AutoPrice: &manual}
	if len(gatewayPriceChanges(&old, quote)) > 0 {
		t.Fatal("manual price overwritten")
	}
	old.AutoPrice = &auto
	if gatewayPriceChanges(&old, quote)["unit"] != model.PriceUnitMillionTokens {
		t.Fatal("automatic price not migrated")
	}
	old.MemberPointsPerUnit = 2
	if len(gatewayPriceChanges(&old, quote)) > 0 {
		t.Fatal("manual member rate overwritten")
	}
	quote = GatewayModel{Type: model.TaskTypeAudio}
	if !applyTokenQuote(&quote, gatewayPricingModel{BillingMode: "tiered_expr", BillingExpr: `v2:tier("base", p*5+c*40*(ao>0?0:1)+ai*40+ao*150)`}, 1) {
		t.Fatal(quote)
	}
	q = (&model.ModelPrice{Unit: quote.Unit, TokenPricing: quote.TokenPricing}).TokenQuote()
	if q == nil || !q.AudioExclusive || q.Tiers[0].Rates["ao"] != 3750 || q.Tiers[0].Rates["ai"] != 1000 {
		t.Fatal(quote)
	}
	quote = GatewayModel{Type: model.TaskTypeText}
	if !applyTokenQuote(&quote, gatewayPricingModel{ModelRatio: .5, CompletionRatio: 2, CacheRatio: &discount}, 1) {
		t.Fatal(quote)
	}
	q = (&model.ModelPrice{Unit: quote.Unit, TokenPricing: quote.TokenPricing}).TokenQuote()
	if q == nil || q.Tiers[0].Rates["p"] != q.USD/.04 || q.Tiers[0].Rates["c"] != 2*q.USD/.04 {
		t.Fatal(quote)
	}
}

func TestTokenBillValidation(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":{"id":"r","model":"chat","total_cost":0.024,"quota":12000,"tokens_prompt":9}}`)
	}))
	defer s.Close()
	p := NewEasyAPIProvider(s.URL, "", nil)
	for _, v := range [][2]string{{"r", "chat"}, {"other", "chat"}, {"r", "audio"}} {
		b, err := p.TokenBill(context.Background(), v[0], v[1])
		if valid := v[0] == "r" && v[1] == "chat"; valid != (err == nil) || valid && b.Input != 9 {
			t.Fatal(v, b, err)
		}
	}
}

// 仅用于独立的临时 MySQL，绝不读取业务 DSN。
func TestTokenBillingMySQL(t *testing.T) {
	port := os.Getenv("EASYTV_TOKEN_TEST_PORT")
	if port == "" {
		t.Skip("requires dedicated loopback test MySQL")
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SQL_DSN", "root@tcp(127.0.0.1:"+port+")/easytv_asset_lab?parseTime=true&charset=utf8mb4")
	old := model.DB
	defer func() { model.DB = old }()
	if err := model.InitAssetLabDB(); err != nil {
		t.Fatal(err)
	}
	db := model.DB
	conn, _ := db.DB()
	defer conn.Close()
	uid := int(time.Now().UnixNano()%1000000000) + 1
	var seq atomic.Int32
	var delay atomic.Bool
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/audio/speech":
			w.Header().Set("X-EasyAPI-Request-Id", fmt.Sprintf("a%d-%d", uid, seq.Add(1)))
			fmt.Fprint(w, "sound")
		case "/v1/chat/completions":
			w.Header().Set("X-EasyAPI-Request-Id", fmt.Sprintf("r%d-%d", uid, seq.Add(1)))
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if body["stream"] == true {
				if body["stream_options"] == nil {
					t.Error("missing stream usage option")
				}
				fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}

data: {"usage":{"total_tokens":100},"choices":[]}

data: [DONE]

`)
				return
			}
			fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"}}]}`)
		case "/v1/generation":
			if delay.Load() {
				http.NotFound(w, r)
				return
			}
			fmt.Fprintf(w, `{"data":{"id":%q,"model":"chat","total_cost":0.024,"quota":12000}}`, r.URL.Query().Get("id"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer s.Close()
	p := NewEasyAPIProvider(s.URL, "", nil)
	service.RegisterProvider(p)
	defer service.RemoveProvider(p.Name())
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	auto := true
	price := &model.ModelPrice{Model: fmt.Sprintf("text-%d", uid), Type: "text", Unit: model.PriceUnitCall, PointsPerUnit: 1, AutoPrice: &auto}
	check(price.Insert())
	quote := buildGatewayModel(gatewayPricingModel{Model: price.Model, BillingMode: "tiered_expr", BillingExpr: `v2:tier("base",p*0.4+c*1.6+cr*0.008)`}, 1, true)
	delta := gatewayPriceChanges(price, quote)
	if len(delta) == 0 {
		t.Fatal("missing quote")
	}
	check(model.UpdateGatewayPriceFields(price, delta))
	row, err := model.GetModelPrice(price.Model)
	check(err)
	if row.TokenQuote() == nil || row.PointsPerUnit != 2 || row.TokenQuote().Tiers[0].Rates["cr"] != .2 {
		t.Fatal(row)
	}
	check(db.Model(&model.ModelPrice{}).Where("id=?", row.Id).Updates(map[string]any{"auto_price": false, "unit": "call", "points_per_unit": 9, "token_pricing": ""}).Error)
	if model.UpdateGatewayPriceFields(row, delta) == nil {
		t.Fatal("stale sync overwrote manual price")
	}
	_, err = model.GrantPoints(db, uid, model.LotSourceAdmin, 10, time.Now().Unix()+3600, 0, 0, model.PointLogGrant, "test", "initial", "test", 0)
	check(err)
	for i := 1; i <= 3; i++ {
		task := &model.GenerationTask{UserId: uid, Type: model.TaskTypeText, Provider: p.Name(), Model: "chat", MeterRate: 1}
		check(task.Insert())
		check(service.FreezeTaskPoints(task, 3))
		check(model.SetTaskRunning(task.Id))
		chat := service.MeterTaskProvider(p, task).(service.TextChatter)
		var err error
		if i == 2 {
			_, err = chat.(*EasyAPIProvider).ChatStream("chat", "hello", service.ChatParams{}, nil, nil)
		} else {
			_, err = chat.Chat("chat", "hi")
		}
		check(err)
		if i == 3 {
			delay.Store(true)
		}
		check(service.CompleteTask(task.Id, 0, "", "ok"))
		saved, err := model.GetTaskById(task.Id)
		check(err)
		if i == 3 {
			if saved.MeterNext == 0 || model.GetFrozenPoints(uid) != 3 || saved.CostPoints != 0 {
				t.Fatal("missing pending reserve", saved)
			}
			delay.Store(false)
			saved.MeterNext = time.Now().Unix() - 1
			check(db.Model(saved).UpdateColumn("meter_next", saved.MeterNext).Error)
			check(service.ReconcileTokenBill(saved))
			check(service.ReconcileTokenBill(saved))
			saved, err = model.GetTaskById(task.Id)
			check(err)
		}
		if saved.MeterMicros != 600000 || saved.MeterNext != 0 || saved.PointsFrozen != i*6/10-(i-1)*6/10 {
			t.Fatal(saved)
		}
		if err := service.CompleteTask(task.Id, 0, "", "again"); err == nil {
			t.Fatal("duplicate completion")
		}
		var carry model.TokenCarry
		check(db.Where("payer=?", uid).Take(&carry).Error)
		if carry.Micros != int64(i*600000%1000000) || model.GetPointsBalance(db, uid) != 10-i*6/10 || model.GetFrozenPoints(uid) != 0 {
			t.Fatal(i, carry, model.GetPointsBalance(db, uid))
		}
	}
	for _, fail := range []bool{true, false} {
		task := &model.GenerationTask{UserId: uid, Type: model.TaskTypeAudio, Provider: p.Name(), Model: "chat", MeterRate: 1}
		check(task.Insert())
		check(service.FreezeTaskPoints(task, 3))
		check(model.SetTaskRunning(task.Id))
		audio := service.MeterTaskProvider(p, task).(*EasyAPIProvider)
		_, err = audio.Speech(task.Model, "one", "")
		check(err)
		if fail {
			check(service.FailTask(task.Id, "simulated error"))
			if model.GetPointsBalance(db, uid) != 9 {
				t.Fatal("failure refund")
			}
			continue
		}
		_, err = audio.Speech(task.Model, "two", "")
		check(err)
		check(service.CompleteTask(task.Id, 0, "", "ok"))
		saved, err := model.GetTaskById(task.Id)
		check(err)
		if saved.MeterMicros != 1200000 || saved.CostPoints != 2 || model.GetPointsBalance(db, uid) != 7 {
			t.Fatal("two segments", saved)
		}
	}
	expired := &model.GenerationTask{UserId: uid, Type: model.TaskTypeText, Provider: p.Name(), Model: "chat", MeterRate: 1}
	check(expired.Insert())
	check(service.FreezeTaskPoints(expired, 3))
	check(model.SetTaskRunning(expired.Id))
	check(service.CompleteTask(expired.Id, 0, "", "pending"))
	expired, err = model.GetTaskById(expired.Id)
	check(err)
	expired.MeterNext = time.Now().Unix() - 1
	expired.FinishedAt = time.Now().Unix() - 86500
	check(db.Model(expired).Updates(map[string]any{"meter_next": expired.MeterNext, "finished_at": expired.FinishedAt}).Error)
	check(service.ReconcileTokenBill(expired))
	if model.GetFrozenPoints(uid) != 0 || model.GetPointsBalance(db, uid) != 7 {
		t.Fatal("timeout failed to release reserve")
	}
	var lots int64
	check(db.Model(&model.PointLot{}).Where("user_id=?", uid).Count(&lots).Error)
	if lots != 1 {
		t.Fatal("refund created extra lots", lots)
	}
}
