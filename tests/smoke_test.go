package tests

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/router"
	"easytv-api/setting"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

// initMockDB 使用 sqlmock 初始化 GORM（无需真实 MySQL）。
// sqlmock 默认对未注册的查询返回错误 → 可覆盖 DB 错误路径。
func initMockDB(t *testing.T) sqlmock.Sqlmock {
	t.Helper()
	sqlDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock new failed: %v", err)
	}
	db, err := gorm.Open(mysql.New(mysql.Config{
		Conn:                      sqlDB,
		SkipInitializeWithVersion: true,
	}), &gorm.Config{})
	if err != nil {
		t.Fatalf("gorm open failed: %v", err)
	}
	model.SwapDBForTest(db)
	// 审计日志由后台协程异步落库：让它在用例期间不碰 mock，
	// 否则会和用例登记期望的动作抢同一个 mock，偶发吃掉期望或被竞态检测拦下。
	t.Cleanup(model.ReplaceAuditLogWriter(func([]*model.AuditLog) error { return nil }))
	return mock
}

func initTestRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	router.SetRouter(r)
	return r
}

func do(t *testing.T, r *gin.Engine, method, path, body string, headers map[string]string) (int, map[string]any) {
	t.Helper()
	var req *http.Request
	if body != "" {
		req = httptest.NewRequest(method, path, bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	return w.Code, resp
}

// TestAnonymousEndpoints 匿名接口契约测试（无需 DB 交互的路径）。
func TestAnonymousEndpoints(t *testing.T) {
	initMockDB(t)
	r := initTestRouter()

	// 1. 用户分组（匿名可访问）
	code, resp := do(t, r, "GET", "/user/groups", "", nil)
	if code != http.StatusOK || resp["success"] != true {
		t.Fatalf("groups: code=%d resp=%v", code, resp)
	}

	// 2. OAuth providers 列表（匿名可访问）
	code, resp = do(t, r, "GET", "/oauth/providers", "", nil)
	if code != http.StatusOK || resp["success"] != true {
		t.Fatalf("oauth providers: code=%d resp=%v", code, resp)
	}

	// 3. 未登录访问 /user/self 应返回鉴权失败
	code, resp = do(t, r, "GET", "/user/self", "", nil)
	if code != http.StatusOK || resp["success"] != false {
		t.Fatalf("unauth self should fail: code=%d resp=%v", code, resp)
	}

	// 4. 微信 preauth 未配置 → 返回配置缺失（接口存在、契约正确）
	code, resp = do(t, r, "POST", "/wechat/oauth/preauth", `{}`, nil)
	if code != http.StatusOK || resp["success"] != false {
		t.Fatalf("wechat preauth: code=%d resp=%v", code, resp)
	}

	// 5. 微信 login-status 缺 evidence → expired
	code, resp = do(t, r, "GET", "/wechat/oauth/login-status?evidence=", "", nil)
	if code != http.StatusOK || resp["success"] != true {
		t.Fatalf("wechat login-status: code=%d resp=%v", code, resp)
	}

	// 6. 未知 OAuth provider → 错误提示
	code, resp = do(t, r, "GET", "/oauth/unknown?state=abc", "", nil)
	if code != http.StatusOK || resp["success"] != false {
		t.Fatalf("unknown oauth: code=%d resp=%v", code, resp)
	}

	// 7. console exchange 接口存在（空 ticket 返回 200 与错误提示）
	for _, path := range []string{
		"/user/console_access/exchange",
	} {
		code, resp = do(t, r, "POST", path, `{}`, nil)
		if code != http.StatusOK {
			t.Fatalf("%s should return 200: code=%d", path, code)
		}
	}

	// 8. 验证码发送：发信开关没开时明确报「未开通」，不能假装发送成功
	code, resp = do(t, r, "GET", "/verification?email=new@example.com", "", nil)
	if code != http.StatusOK || resp["success"] != false || !strings.Contains(fmt.Sprint(resp["message"]), "未开通") {
		t.Fatalf("verification without mail channel: code=%d resp=%v", code, resp)
	}

	// 9. DEBUG 联调模式：验证码打进日志，接口可用
	common.DebugEnabled = true
	code, resp = do(t, r, "GET", "/verification?email=new2@example.com", "", nil)
	common.DebugEnabled = false
	if code != http.StatusOK || resp["success"] != true {
		t.Fatalf("verification in debug mode: code=%d resp=%v", code, resp)
	}

	// 10. 注册必须带验证码，且验证码要对得上（发信开关没开也一样）
	code, resp = do(t, r, "POST", "/user/register", `{"username":"new3@example.com","password":"12345678"}`, nil)
	if code != http.StatusOK || resp["success"] != false || !strings.Contains(fmt.Sprint(resp["message"]), "验证码") {
		t.Fatalf("register without code: code=%d resp=%v", code, resp)
	}
	code, resp = do(t, r, "POST", "/user/register", `{"username":"new3@example.com","password":"12345678","verification_code":"000000"}`, nil)
	if code != http.StatusOK || resp["success"] != false || !strings.Contains(fmt.Sprint(resp["message"]), "验证码错误") {
		t.Fatalf("register with wrong code: code=%d resp=%v", code, resp)
	}
}

// TestAuthValidation 鉴权校验逻辑测试（EasyTV-User 头 + 无效 token → 鉴权失败）。
func TestAuthValidation(t *testing.T) {
	initMockDB(t)
	r := initTestRouter()

	headers := map[string]string{
		"Authorization": "Bearer invalidtoken",
		"EasyTV-User":   "1",
	}
	// sqlmock 未注册查询 → DB 报错 → 鉴权失败（非 500，统一 JSON 错误）
	code, resp := do(t, r, "GET", "/user/self", "", headers)
	if code != http.StatusOK || resp["success"] != false {
		t.Fatalf("invalid token should fail: code=%d resp=%v", code, resp)
	}

	// 缺少 EasyTV-User 头 → 鉴权失败
	headersNoUser := map[string]string{
		"Authorization": "Bearer sometoken",
	}
	code, resp = do(t, r, "GET", "/user/self", "", headersNoUser)
	if code != http.StatusOK || resp["success"] != false {
		t.Fatalf("missing EasyTV-User should fail: code=%d resp=%v", code, resp)
	}
}

// TestSmsLogin 手机号验证码登录（验证码走内存兜底，SubMail 发送为联调日志模式）。
func TestSmsLogin(t *testing.T) {
	const mobile = "13812341234"

	// 1. 手机号格式错误（不触达 DB）
	initMockDB(t)
	r := initTestRouter()
	code, resp := do(t, r, "POST", "/user/sms_login", `{"mobile":"12345","code":"123456"}`, nil)
	if code != http.StatusOK || resp["success"] != false {
		t.Fatalf("bad mobile should fail: code=%d resp=%v", code, resp)
	}

	// 2. 验证码错误（内存兜底无记录 → 校验失败，不触达 DB）
	code, resp = do(t, r, "POST", "/user/sms_login", `{"mobile":"`+mobile+`","code":"000000"}`, nil)
	if code != http.StatusOK || resp["success"] != false {
		t.Fatalf("wrong code should fail: code=%d resp=%v", code, resp)
	}

	// 3. 成功登录：自动注册 + 签发 access_token
	mock := initMockDB(t)
	r = initTestRouter()
	common.RegisterVerificationCodeWithKey(mobile, "123456", common.SmsLoginPurpose)
	// 手机号未注册，使用运营自定义的礼包，完整检查注册事务及签发结果。
	for key, value := range map[string]string{setting.GrowthSignupPoints: "17", setting.GrowthSignupValidDays: "6", setting.GrowthSignupDailyIpLimit: "2"} {
		old, _ := model.CachedSetting(key)
		model.SetSettingCache(key, value)
		t.Cleanup(func() { model.SetSettingCache(key, old) })
	}
	mock.ExpectQuery("SELECT .* FROM .user. WHERE username").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectQuery("SELECT count.*user.*aff_code").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(0))
	mock.ExpectQuery("SELECT GET_LOCK").WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(1))
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT count.*track_event").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
	mock.ExpectExec("INSERT INTO .user.").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("INSERT INTO .track_event.").WillReturnResult(sqlmock.NewResult(2, 1))
	mock.ExpectExec("INSERT INTO .point_lot.").WillReturnResult(sqlmock.NewResult(3, 1))
	mock.ExpectQuery("SELECT .*point_lot").WillReturnRows(sqlmock.NewRows([]string{"total"}).AddRow(17))
	mock.ExpectExec("INSERT INTO .point_log.").WillReturnResult(sqlmock.NewResult(4, 1))
	mock.ExpectCommit()
	mock.ExpectExec("SELECT RELEASE_LOCK").WillReturnResult(sqlmock.NewResult(0, 1))
	// setupLogin：记录登录时间 → 读用户（access_token 为空）→ 查重 → 写入新 token
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE `user` SET .*last_login_at").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	userRow := sqlmock.NewRows([]string{
		"id", "username", "password", "nickname", "role", "status", "github_id", "discord_id",
		"oidc_id", "wechat_id", "wechat_nickname", "telegram_id", "access_token", "quota",
		"used_quota", "request_count", "group", "aff_code", "aff_count", "aff_quota",
		"aff_history", "inviter_id", "deleted_at", "linux_do_id", "setting", "remark", "identity",
		"partner_id", "billing_discount", "stripe_customer", "created_at", "last_login_at",
	}).AddRow(1, mobile, "$2a$10$hash", "138****1234", 1, 1, "", "", "", "", "", "", nil, 0, 0, 0, "default", "", 0, 0, 0, 0, nil, "", "", "", "", 0, 1.0, "", 0, 0)
	mock.ExpectQuery("SELECT .* FROM `user` WHERE id").WillReturnRows(userRow)
	mock.ExpectQuery("SELECT .* FROM `user` WHERE .*access_token").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE `user` SET .*access_token").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	code, resp = do(t, r, "POST", "/user/sms_login", `{"mobile":"`+mobile+`","code":"123456"}`, nil)
	if code != http.StatusOK || resp["success"] != true {
		t.Fatalf("sms login should succeed: code=%d resp=%v", code, resp)
	}
	data, _ := resp["data"].(map[string]any)
	if data == nil || data["access_token"] == nil || data["access_token"] == "" {
		t.Fatal("sms login should return access_token")
	}
	gift, _ := data["signup_gift"].(map[string]any)
	if gift["points"] != float64(17) || gift["valid_days"] != float64(6) {
		t.Fatalf("unexpected signup gift: %v", gift)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPublicGrowthSettingsAndRegistration(t *testing.T) {
	initMockDB(t)
	r := initTestRouter()
	for key, value := range map[string]string{
		"RegisterEnabled": "false", "PasswordLoginEnabled": "false", setting.GrowthSignupPoints: "50", setting.GrowthTaskFirstCanvas: "5", setting.GrowthTaskFirstVideo: "10", setting.GrowthTaskFirstWork: "20", setting.GrowthTaskFirstInvite: "", setting.GrowthTaskValidDays: "0", setting.GrowthInviteInviteePoints: "0", setting.GrowthPartnerRebateMonths: "0", setting.GrowthBonusDefaultValidDays: "0", setting.GrowthBonusPointsValidDays: "12",
	} {
		old, _ := model.CachedSetting(key)
		model.SetSettingCache(key, value)
		t.Cleanup(func() { model.SetSettingCache(key, old) })
	}
	_, resp := do(t, r, "GET", "/app/config", "", nil)
	data := resp["data"].(map[string]any)
	if data["registration_enabled"] != false || data["password_register_enabled"] != false || data["password_login_enabled"] != false {
		t.Fatal("unexpected login switches")
	}
	g := data["growth"].(map[string]any)
	tasks := g["task_points"].(map[string]any)
	if len(tasks) != 4 || tasks["first_canvas"] != 5.0 || tasks["first_video"] != 10.0 || tasks["first_work"] != 20.0 || tasks["first_invite"] != 100.0 {
		t.Fatal(tasks)
	}
	if g["signup_points"] != 50.0 || g["task_valid_days"] != 30.0 || g["invite_invitee_points"] != 0.0 || g["partner_rebate_months"] != 0.0 {
		t.Fatal("invalid growth values")
	}
	cfg := setting.GetGrowthConfig()
	if cfg.BonusPointsValidDays != 12 || cfg.BonusDefaultValidDays != 0 {
		t.Fatal("bonus eligibility and point validity must be independent")
	}
	_, resp = do(t, r, "POST", "/user/register", "{}", nil)
	if resp["success"] != false || !strings.Contains(fmt.Sprint(resp["message"]), "未开放") {
		t.Fatal(resp)
	}
}
