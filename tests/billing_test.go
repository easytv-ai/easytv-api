package tests

import (
	"net/http"
	"testing"
	"time"

	"easytv-api/model"
	"easytv-api/service"

	"github.com/DATA-DOG/go-sqlmock"
)

func planRow() *sqlmock.Rows {
	return sqlmock.NewRows([]string{
		"id", "code", "name", "featured", "monthly_origin", "monthly_price", "monthly_points",
		"add_on_points", "add_on_price", "concurrent", "storage_gb", "sort_order", "status",
	}).AddRow(2, "creator", "创作", true, 399, 259, 1800, 800, 69, 10, 130, 1, 1)
}

func packRow() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"id", "code", "points", "valid_days", "origin", "member_price", "featured", "sort_order", "status"}).
		AddRow(3, "p365", 6000, 365, 299, 199, true, 2, 1)
}

// TestBillingQuoteMembership 会员报价与前端 quoteMembership 一致：259×12×0.62 = 1927。
func TestBillingQuoteMembership(t *testing.T) {
	mock := initMockDB(t)
	// 匿名（userId=0）不查会员
	mock.ExpectQuery("SELECT .* FROM `membership_plan` WHERE code = \\?").WillReturnRows(planRow())

	q, err := service.BuildQuote(service.QuoteRequest{Kind: "membership", PlanCode: "creator", Edition: "creator", Cycle: "year"}, 0)
	if err != nil {
		t.Fatalf("quote: %v", err)
	}
	if q.Price != 1927 || q.Origin != 4788 || q.Points != 1800 || q.Months != 12 || q.Seats != 1 {
		t.Fatalf("unexpected quote: %+v", q)
	}
	if q.Title != "创作会员 · 创作 · 按年购买" {
		t.Fatalf("title = %q", q.Title)
	}

	// 团队版 3 席按季 + 加购：259×3×0.85×3×0.9 = 1782.8→1783，加购 69×3×0.9 = 186.3→186
	mock.ExpectQuery("SELECT .* FROM `membership_plan` WHERE code = \\?").WillReturnRows(planRow())
	q, err = service.BuildQuote(service.QuoteRequest{Kind: "membership", PlanCode: "creator", Edition: "team", Cycle: "quarter", Seats: 3, AddOn: true}, 0)
	if err != nil {
		t.Fatalf("team quote: %v", err)
	}
	if q.Price != 1783+186 || q.Points != 1800*3+800*3 || q.AddOnPrice != 186 {
		t.Fatalf("unexpected team quote: %+v", q)
	}

	// 席位越界
	mock.ExpectQuery("SELECT .* FROM `membership_plan` WHERE code = \\?").WillReturnRows(planRow())
	if _, err := service.BuildQuote(service.QuoteRequest{Kind: "membership", PlanCode: "creator", Edition: "team", Cycle: "month", Seats: 1}, 0); err == nil {
		t.Fatal("seats below min should fail")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet: %v", err)
	}
}

// TestBillingQuotePointPack 积分包：非会员原价，会员会员价。
func TestBillingQuotePointPack(t *testing.T) {
	mock := initMockDB(t)
	// 登录用户：先查会员（无记录）再查积分包
	mock.ExpectQuery("SELECT .* FROM `membership` WHERE user_id = \\?").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectQuery("SELECT .* FROM `point_pack` WHERE code = \\?").WillReturnRows(packRow())
	q, err := service.BuildQuote(service.QuoteRequest{Kind: "points", PackCode: "p365"}, 8)
	if err != nil {
		t.Fatalf("quote: %v", err)
	}
	if q.Price != 299 || q.Points != 6000 || q.ValidDays != 365 || q.IsMember {
		t.Fatalf("non-member quote: %+v", q)
	}

	// 有效会员 → 会员价
	future := int64(4102444800) // 2100-01-01
	mock.ExpectQuery("SELECT .* FROM `membership` WHERE user_id = \\?").WillReturnRows(
		sqlmock.NewRows([]string{"id", "user_id", "plan_code", "expires_at", "status"}).AddRow(1, 8, "creator", future, "active"))
	mock.ExpectQuery("SELECT .* FROM `point_pack` WHERE code = \\?").WillReturnRows(packRow())
	q, err = service.BuildQuote(service.QuoteRequest{Kind: "points", PackCode: "p365"}, 8)
	if err != nil {
		t.Fatalf("member quote: %v", err)
	}
	if q.Price != 199 || !q.IsMember || q.Title != "6000 积分 · 有效期 1 年" {
		t.Fatalf("member quote: %+v", q)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet: %v", err)
	}
}

// TestEstimateTaskPoints 视频按秒×数量，会员价生效；未定价拒绝。
func TestEstimateTaskPoints(t *testing.T) {
	mock := initMockDB(t)
	priceRow := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"id", "model", "type", "label", "unit", "points_per_unit", "member_points_per_unit", "status"}).
			AddRow(1, "kling-v1", "video", "可灵", "second", 8, 6, 1)
	}
	mock.ExpectQuery("SELECT .* FROM `model_price` WHERE model = \\?").WillReturnRows(priceRow())
	points, _, err := service.EstimateTaskPoints("video", "kling-v1", `{"duration":10,"count":2}`, false)
	if err != nil || points != 8*10*2 {
		t.Fatalf("estimate: points=%d err=%v", points, err)
	}
	mock.ExpectQuery("SELECT .* FROM `model_price` WHERE model = \\?").WillReturnRows(priceRow())
	points, _, err = service.EstimateTaskPoints("video", "kling-v1", `{"duration":"5s"}`, true)
	if err != nil || points != 6*5 {
		t.Fatalf("member estimate: points=%d err=%v", points, err)
	}
	// 类型不匹配
	mock.ExpectQuery("SELECT .* FROM `model_price` WHERE model = \\?").WillReturnRows(priceRow())
	if _, _, err := service.EstimateTaskPoints("image", "kling-v1", `{}`, false); err == nil {
		t.Fatal("type mismatch should fail")
	}
	// 未定价
	mock.ExpectQuery("SELECT .* FROM `model_price` WHERE model = \\?").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	if _, _, err := service.EstimateTaskPoints("video", "unknown", `{}`, false); err != model.ErrNotFound {
		t.Fatalf("unpriced should be ErrNotFound, got %v", err)
	}
}

// TestEstimateTaskPointsPromo 促销价：有效期内取 min(标准价/会员价, 促销价)，过期或高于原价时忽略。
func TestEstimateTaskPointsPromo(t *testing.T) {
	mock := initMockDB(t)
	now := time.Now().Unix()
	cols := []string{"id", "model", "type", "label", "unit", "points_per_unit", "member_points_per_unit", "promo_points_per_unit", "promo_label", "promo_starts_at", "promo_ends_at", "status"}
	row := func(promo int, starts, ends int64) *sqlmock.Rows {
		return sqlmock.NewRows(cols).AddRow(1, "seedance-2.0", "video", "Seedance", "second", 10, 8, promo, "首发 5 折", starts, ends, 1)
	}
	// 促销 5 分，非会员 10 → 5；会员 8 → 5
	mock.ExpectQuery("SELECT .* FROM `model_price` WHERE model = \\?").WillReturnRows(row(5, now-60, now+3600))
	points, _, err := service.EstimateTaskPoints("video", "seedance-2.0", `{"duration":4}`, false)
	if err != nil || points != 5*4 {
		t.Fatalf("promo estimate: points=%d err=%v", points, err)
	}
	mock.ExpectQuery("SELECT .* FROM `model_price` WHERE model = \\?").WillReturnRows(row(5, now-60, now+3600))
	points, _, err = service.EstimateTaskPoints("video", "seedance-2.0", `{"duration":4}`, true)
	if err != nil || points != 5*4 {
		t.Fatalf("promo member estimate: points=%d err=%v", points, err)
	}
	// 促销 9 分高于会员价 8：会员仍按 8
	mock.ExpectQuery("SELECT .* FROM `model_price` WHERE model = \\?").WillReturnRows(row(9, 0, 0))
	points, _, err = service.EstimateTaskPoints("video", "seedance-2.0", `{"duration":1}`, true)
	if err != nil || points != 8 {
		t.Fatalf("promo above member price should be ignored: points=%d err=%v", points, err)
	}
	// 已过期：按标准价
	mock.ExpectQuery("SELECT .* FROM `model_price` WHERE model = \\?").WillReturnRows(row(5, now-7200, now-3600))
	points, _, err = service.EstimateTaskPoints("video", "seedance-2.0", `{"duration":1}`, false)
	if err != nil || points != 10 {
		t.Fatalf("expired promo should be ignored: points=%d err=%v", points, err)
	}
	// 未开始：按标准价
	mock.ExpectQuery("SELECT .* FROM `model_price` WHERE model = \\?").WillReturnRows(row(5, now+3600, 0))
	points, _, err = service.EstimateTaskPoints("video", "seedance-2.0", `{"duration":1}`, false)
	if err != nil || points != 10 {
		t.Fatalf("not-started promo should be ignored: points=%d err=%v", points, err)
	}
}

// TestEstimateTaskPointsResolution 分辨率和参考视频按倍率表计价；没表时仍是单价 × 秒数。
func TestEstimateTaskPointsResolution(t *testing.T) {
	mock := initMockDB(t)
	factors := `{"resolution":{"720P":1,"1080P":1.5},"video_input":{"1080P":1.2}}`
	row := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"id", "model", "type", "label", "unit", "points_per_unit", "member_points_per_unit", "status", "price_factors"}).
			AddRow(1, "kling-v1", "video", "可灵", "second", 10, 8, 1, factors)
	}
	expect := func(params, inputs string, member bool, want int) {
		t.Helper()
		mock.ExpectQuery("SELECT .* FROM `model_price` WHERE model = \\?").WillReturnRows(row())
		points, _, err := service.EstimateTaskPointsWithInputs("video", "kling-v1", params, inputs, member)
		if err != nil || points != want {
			t.Fatalf("params=%s inputs=%s points=%d want=%d err=%v", params, inputs, points, want, err)
		}
	}
	expect(`{"duration":4,"resolution":"720P"}`, "", false, 40)
	expect(`{"duration":4,"resolution":"1080p"}`, "", false, 60)
	expect(`{"duration":4,"resolution":"1080P"}`, `[{"asset_id":7,"role":"reference_video"}]`, false, 72)
	expect(`{"duration":4,"resolution":"1080P"}`, `[{"asset_id":1,"role":"first_frame"}]`, true, 48)
	expect(`{"duration":4}`, "", false, 40)
}

// TestEstimateWanReferenceSeconds 万相 3.0：3 秒成片 + 5 秒参考视频，480P 按 8 秒计。
func TestEstimateWanReferenceSeconds(t *testing.T) {
	mock := initMockDB(t)
	factors := `{"resolution":{"1080P":2,"480P":0.5,"720P":1},"video_input_bill_seconds":true}`
	mock.ExpectQuery("SELECT .* FROM `model_price` WHERE model = \\?").WillReturnRows(
		sqlmock.NewRows([]string{"id", "model", "type", "label", "unit", "points_per_unit", "member_points_per_unit", "status", "price_factors"}).
			AddRow(1, "wan3.0-video", "video", "万相", "second", 16, 16, 1, factors),
	)
	mock.ExpectQuery("SELECT .* FROM `asset` WHERE id IN").WillReturnRows(
		sqlmock.NewRows([]string{"duration"}).AddRow(5.0),
	)
	points, _, err := service.EstimateTaskPointsWithInputs("video", "wan3.0-video", `{"duration":3,"resolution":"480P"}`, `[{"asset_id":661,"role":"reference_video"}]`, false)
	if err != nil || points != 64 {
		t.Fatalf("points=%d err=%v", points, err)
	}
}

// TestEstimateTaskPointsUpscale 图片高清按原图像素 × 倍数² 计费；普通生图不吃 scale。
func TestEstimateTaskPointsUpscale(t *testing.T) {
	mock := initMockDB(t)
	row := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"id", "model", "type", "label", "unit", "points_per_unit", "member_points_per_unit", "status"}).
			AddRow(1, "image-edit", "image", "高清", "image", 8, 6, 1)
	}
	// stored：素材库里记的原图宽高（0 表示没记，此时才用客户端申报的）
	expectWith := func(params, inputs string, stored [2]int, member bool, want int) {
		t.Helper()
		mock.ExpectQuery("SELECT .* FROM `model_price` WHERE model = \\?").WillReturnRows(row())
		if inputs != "" {
			mock.ExpectQuery("SELECT .* FROM `asset` WHERE id = \\?").WillReturnRows(
				sqlmock.NewRows([]string{"id", "width", "height"}).AddRow(1, stored[0], stored[1]))
		}
		points, _, err := service.EstimateTaskPointsWithInputs("image", "image-edit", params, inputs, member)
		if err != nil || points != want {
			t.Fatalf("params=%s inputs=%s member=%v points=%d want=%d err=%v", params, inputs, member, points, want, err)
		}
	}
	src := `[{"asset_id":1,"role":"image"}]`
	expect := func(params string, member bool, want int) {
		t.Helper()
		expectWith(params, src, [2]int{}, member, want)
	}
	expect(`{"edit":"upscale","scale":2,"width":1024,"height":1024}`, false, 9)
	expect(`{"edit":"upscale","scale":4,"width":1024,"height":1024}`, false, 34)
	expect(`{"edit":"upscale","scale":6,"width":1024,"height":1024}`, false, 76)
	expect(`{"edit":"upscale","scale":2,"width":2048,"height":2048}`, false, 34)
	expect(`{"edit":"upscale","scale":2,"width":1024,"height":1024}`, true, 7)
	expect(`{"edit":"upscale","scale":4}`, false, 32)
	expect(`{"edit":"upscale","scale":6}`, false, 72)
	expect(`{"edit":"upscale","scale":3,"width":1024,"height":1024}`, false, 9)
	expect(`{"edit":"upscale","scale":2,"width":100,"height":100}`, false, 8)
	expect(`{"edit":"upscale","scale":4,"width":100,"height":100}`, false, 32)
	expect(`{"edit":"upscale","scale":6,"width":100,"height":100}`, false, 72)
	expectWith(`{"scale":4,"width":1024,"height":1024}`, "", [2]int{}, false, 8)
	// 素材库记了原图尺寸：以它为准，客户端申报 1x1 不能把 2048 的原图按保底价算
	expectWith(`{"edit":"upscale","scale":2,"width":1,"height":1}`, src, [2]int{2048, 2048}, false, 34)
	// 没带原图的「高清」不是高清，按普通生图算
	expectWith(`{"edit":"upscale","scale":6}`, "", [2]int{}, false, 8)
}

// TestEstimateTaskPointsImageTiers 图片表达式分档：2K 输出 ×2 + 输入图 ×0.08（加法）。
func TestEstimateTaskPointsImageTiers(t *testing.T) {
	mock := initMockDB(t)
	factors := `{"image_input_ratio":0.08,"image_output_tier":{"1K":1,"2K":2}}`
	row := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"id", "model", "type", "label", "unit", "points_per_unit", "member_points_per_unit", "status", "price_factors"}).
			AddRow(1, "qwen-image", "image", "千问图", "image", 7, 0, 1, factors)
	}
	expect := func(params, inputs string, want int) {
		t.Helper()
		mock.ExpectQuery("SELECT .* FROM `model_price` WHERE model = \\?").WillReturnRows(row())
		points, _, err := service.EstimateTaskPointsWithInputs("image", "qwen-image", params, inputs, false)
		if err != nil || points != want {
			t.Fatalf("params=%s inputs=%s points=%d want=%d err=%v", params, inputs, points, want, err)
		}
	}
	expect(`{"count":1,"size":"1024x1024"}`, `[]`, 7)
	expect(`{"count":1,"size":"2048x2048"}`, `[]`, 14)
	expect(`{"count":1,"size":"2048x2048"}`, `[{"asset_id":1,"role":"reference_image"}]`, 15)
	expect(`{"count":1}`, `[{"asset_id":1,"role":"reference_image"},{"asset_id":2,"role":"style"}]`, 9)
}

func TestImagePriceByTask(t *testing.T) {
	mock := initMockDB(t)
	for _, tc := range []struct {
		name, factors, params, inputs string
		base, want                    int
	}{
		{"gpt-image-2", `{"image_quality":{"medium":0.909876563,"high":3.613842187},"image_input_ratio":0.14016}`, `{"quality":"std","clarity":"2K"}`, "[]", 8, 8},
		{"gpt-image-2", `{"image_quality":{"high":3.613842187},"image_input_ratio":0.14016}`, `{"clarity":"2K"}`, `[{"role":"reference_image"}]`, 8, 31},
		{"dall-e-3", `{"image_input_ratio":0.5}`, `{"style_preset":7}`, `[{"role":"character"}]`, 8, 8},
		{"gemini-3.1-flash-image", `{"image_output_tier":{"2K":1.45803981,"4K":2.186698294}}`, `{"clarity":"4K","ratio":"16:9"}`, "[]", 13, 29},
		{"qwen-image-3.0-pro", `{"image_output_tier":{"2K":2.000027}}`, `{"size":"2048x2048","count":2}`, "[]", 6, 26},
	} {
		row := sqlmock.NewRows([]string{"id", "model", "type", "unit", "points_per_unit", "status", "price_factors"}).AddRow(1, tc.name, "image", "image", tc.base, 1, tc.factors)
		mock.ExpectQuery("SELECT .* FROM `model_price` WHERE model = \\?").WillReturnRows(row)
		got, _, err := service.EstimateTaskPointsWithInputs("image", tc.name, tc.params, tc.inputs, false)
		if err != nil || got != tc.want {
			t.Fatalf("%s %s got %d want %d, err=%v", tc.name, tc.params, got, tc.want, err)
		}
	}
}

// TestEstimateTaskPointsAudioSeconds 音频统一按秒：显式 duration 与分段文本估算。
func TestEstimateTaskPointsAudioSeconds(t *testing.T) {
	mock := initMockDB(t)
	row := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"id", "model", "type", "label", "unit", "points_per_unit", "member_points_per_unit", "status"}).
			AddRow(1, "tts", "audio", "配音", "second", 1, 0, 1)
	}
	expect := func(params string, want int) {
		t.Helper()
		mock.ExpectQuery("SELECT .* FROM `model_price` WHERE model = \\?").WillReturnRows(row())
		points, _, err := service.EstimateTaskPoints("audio", "tts", params, false)
		if err != nil || points != want {
			t.Fatalf("params=%s points=%d want=%d err=%v", params, points, want, err)
		}
	}
	expect(`{"duration":10}`, 10)
	expect(`{"segments":[{"text":"abcdefgh"},{"text":"abcd"}]}`, 4)
	expect(`{}`, 5)
	// 秒数超出上限直接拒绝，不能靠溢出把积分算成 0 或负数
	mock.ExpectQuery("SELECT .* FROM `model_price` WHERE model = \\?").WillReturnRows(row())
	if points, _, err := service.EstimateTaskPoints("audio", "tts", `{"duration":4611686018427387904}`, false); err == nil {
		t.Fatalf("huge duration should be rejected, got points=%d", points)
	}
}

// TestEstimateVideoSizeCountsAsResolution 视频只传 size 不传 resolution 时按短边归档，不落回基准价。
func TestEstimateVideoSizeCountsAsResolution(t *testing.T) {
	mock := initMockDB(t)
	mock.ExpectQuery("SELECT .* FROM `model_price` WHERE model = \\?").WillReturnRows(
		sqlmock.NewRows([]string{"id", "model", "type", "label", "unit", "points_per_unit", "member_points_per_unit", "status", "price_factors"}).
			AddRow(1, "v", "video", "视频", "second", 10, 0, 1, `{"resolution":{"720P":1,"1080P":1.5}}`))
	points, _, err := service.EstimateTaskPoints("video", "v", `{"duration":4,"size":"1920x1080"}`, false)
	if err != nil || points != 60 {
		t.Fatalf("points=%d err=%v, want 60", points, err)
	}
}

// TestBillingRoutesRequireAuth 付费域用户/管理路由未登录拒绝，公开路由可访问。
func TestBillingRoutesRequireAuth(t *testing.T) {
	mock := initMockDB(t)
	r := initTestRouter()
	for _, tc := range []struct{ method, path string }{
		{"GET", "/user/wallet"}, {"POST", "/user/order"}, {"GET", "/user/order/1"},
		{"GET", "/admin/order"}, {"POST", "/admin/wallet/1/adjust"}, {"PUT", "/admin/billing/promo"},
	} {
		code, resp := do(t, r, tc.method, tc.path, `{}`, nil)
		if code != http.StatusOK || resp["success"] != false {
			t.Fatalf("%s %s should require auth: %v", tc.method, tc.path, resp)
		}
	}
	// 公开：定价页数据
	mock.ExpectQuery("SELECT .* FROM `membership_plan` WHERE status = \\?").WillReturnRows(planRow())
	mock.ExpectQuery("SELECT .* FROM `point_pack` WHERE status = \\?").WillReturnRows(packRow())
	code, resp := do(t, r, "GET", "/billing/plans", "", nil)
	if code != http.StatusOK || resp["success"] != true {
		t.Fatalf("billing plans: %v", resp)
	}
	data := resp["data"].(map[string]any)
	if len(data["plans"].([]any)) != 1 || len(data["packs"].([]any)) != 1 || data["promo"] == nil {
		t.Fatalf("plans payload: %v", data)
	}
}

// TestEstimateSmartDurationBillsLongest duration=-1（模型自定时长）按模型最长一档预扣；没声明档位按 15 秒。
func TestEstimateSmartDurationBillsLongest(t *testing.T) {
	mock := initMockDB(t)
	cols := []string{"id", "model", "type", "label", "unit", "points_per_unit", "member_points_per_unit", "status", "durations"}
	mock.ExpectQuery("SELECT .* FROM `model_price` WHERE model = \\?").WillReturnRows(sqlmock.NewRows(cols).AddRow(1, "v", "video", "视频", "second", 10, 0, 1, "5,10,12"))
	if points, _, err := service.EstimateTaskPoints("video", "v", `{"duration":-1}`, false); err != nil || points != 120 {
		t.Fatalf("declared durations: points=%d err=%v, want 120", points, err)
	}
	mock.ExpectQuery("SELECT .* FROM `model_price` WHERE model = \\?").WillReturnRows(sqlmock.NewRows(cols).AddRow(1, "v", "video", "视频", "second", 10, 0, 1, ""))
	if points, _, err := service.EstimateTaskPoints("video", "v", `{"duration":-1}`, false); err != nil || points != 150 {
		t.Fatalf("no durations: points=%d err=%v, want 150", points, err)
	}
}

// TestEstimateImageClarityAndStyleRefs 清晰度 2K 不带 size 也按 2K 档；风格库追加的参考图计入输入图数量。
func TestEstimateImageClarityAndStyleRefs(t *testing.T) {
	mock := initMockDB(t)
	price := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"id", "model", "type", "label", "unit", "points_per_unit", "member_points_per_unit", "status", "price_factors"}).
			AddRow(1, "seedream-4", "image", "图片", "image", 100, 0, 1, `{"image_output_tier":{"1K":1,"2K":2},"image_input_ratio":0.1}`)
	}
	mock.ExpectQuery("SELECT .* FROM `model_price` WHERE model = \\?").WillReturnRows(price())
	if points, _, err := service.EstimateTaskPoints("image", "seedream-4", `{"clarity":"2K","ratio":"16:9"}`, false); err != nil || points != 200 {
		t.Fatalf("clarity 2K: points=%d err=%v, want 200", points, err)
	}
	mock.ExpectQuery("SELECT .* FROM `model_price` WHERE model = \\?").WillReturnRows(price())
	if points, _, err := service.EstimateTaskPoints("image", "seedream-4", `{"size":"2560x1440"}`, false); err != nil || points != 200 {
		t.Fatalf("2560x1440: points=%d err=%v, want 200", points, err)
	}
	mock.ExpectQuery("SELECT .* FROM `model_price` WHERE model = \\?").WillReturnRows(price())
	mock.ExpectQuery("SELECT .* FROM `style` WHERE id = \\?").WillReturnRows(
		sqlmock.NewRows([]string{"id", "ref_urls"}).AddRow(7, `["/upload/a.png","/upload/b.png","/upload/c.png"]`))
	if points, _, err := service.EstimateTaskPoints("image", "seedream-4", `{"style_preset":7}`, false); err != nil || points != 130 {
		t.Fatalf("style refs: points=%d err=%v, want 130", points, err)
	}
}

// TestEstimateReferenceVideoNeedsDuration 按参考视频秒数计费的模型：量不到参考视频时长就不给价，不能当 0 秒放过去。
func TestEstimateReferenceVideoNeedsDuration(t *testing.T) {
	mock := initMockDB(t)
	mock.ExpectQuery("SELECT .* FROM `model_price` WHERE model = \\?").WillReturnRows(
		sqlmock.NewRows([]string{"id", "model", "type", "label", "unit", "points_per_unit", "member_points_per_unit", "status", "price_factors"}).
			AddRow(1, "wan3.0-video", "video", "万相", "second", 16, 16, 1, `{"video_input_bill_seconds":true}`))
	mock.ExpectQuery("SELECT .* FROM `asset` WHERE id IN").WillReturnRows(
		sqlmock.NewRows([]string{"id", "duration", "url", "storage_key"}).AddRow(661, 0.0, "", ""))
	if points, _, err := service.EstimateTaskPointsWithInputs("video", "wan3.0-video", `{"duration":3}`, `[{"asset_id":661,"role":"reference_video"}]`, false); err == nil {
		t.Fatalf("unknown reference duration should be rejected, got points=%d", points)
	}
}
