package controller

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"easytv-api/common"
	"easytv-api/model"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

func publicationMock(t *testing.T) sqlmock.Sqlmock {
	t.Helper()
	sqlDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	db, err := gorm.Open(mysql.New(mysql.Config{Conn: sqlDB, SkipInitializeWithVersion: true}), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	old := model.DB
	model.SwapDBForTest(db)
	t.Cleanup(func() {
		model.SwapDBForTest(old)
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
		_ = sqlDB.Close()
	})
	return mock
}

func expectSkillState(mock sqlmock.Sqlmock, state int) {
	mock.ExpectQuery("SELECT .* FROM `skill` WHERE").WillReturnRows(sqlmock.NewRows(
		[]string{"id", "user_id", "status", "review_status", "submitted_at", "review_revision"},
	).AddRow(9, 2, model.SkillStatusOn, state, 100, 3))
}

func skillResponse(handler gin.HandlerFunc, body string) string {
	w := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(w)
	ctx.Set("id", 2)
	ctx.Params = gin.Params{{Key: "id", Value: "9"}}
	ctx.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	handler(ctx)
	return w.Body.String()
}

func TestProtectedSkillCannotBeEditedOrDeleted(t *testing.T) {
	mock := publicationMock(t)
	for _, state := range []int{model.SkillReviewPending, model.SkillReviewPublished} {
		for _, handler := range []gin.HandlerFunc{UpdateMySkill, DeleteMySkill} {
			expectSkillState(mock, state)
			if body := skillResponse(handler, `{"title":"改名"}`); !strings.Contains(body, "请先撤回审核或下架") {
				t.Fatalf("state=%d response=%s", state, body)
			}
		}
	}
}

func TestReviewRequiresMatchingSubmission(t *testing.T) {
	mock := publicationMock(t)
	for _, body := range []string{
		`{"action":"approve"}`,
		`{"action":"approve","review_token":"9.2.100"}`,
		`{"action":"reject","review_token":"9.1.100","remark":"无效"}`,
	} {
		expectSkillState(mock, model.SkillReviewPending)
		if got := skillResponse(AdminReviewSkill, body); !strings.Contains(got, "请刷新列表") {
			t.Fatal(got)
		}
	}
	// 审核员看到的内容在写入前被撤回。即使读取时批次正确也不能误通过或发通知。
	expectSkillState(mock, model.SkillReviewPending)
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE .* SET .*review_revision.*WHERE .*review_status = .*COALESCE\\(review_revision, 0\\) = ").
		WithArgs("无效", 4, model.SkillReviewRejected, sqlmock.AnyArg(), 9, 2, 1, 1, 3).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectCommit()
	if got := skillResponse(AdminReviewSkill, `{"action":"reject","review_token":"9.3.100","remark":"无效"}`); !strings.Contains(got, "审核状态已变化") {
		t.Fatal(got)
	}
}

func TestPublicSkillUsesReviewState(t *testing.T) {
	mock := publicationMock(t)
	for _, state := range []int{model.SkillReviewPrivate, model.SkillReviewPending, model.SkillReviewRejected} {
		expectSkillState(mock, state)
		if got := skillResponse(GetPublicSkill, ""); !strings.Contains(got, model.ErrNotFound.Error()) {
			t.Fatal(got)
		}
	}
}

func TestPublicDiscoveryChecksSourceState(t *testing.T) {
	mock := publicationMock(t)
	// 不传 Status 的 Agent 模板列表也必须要求上架、过审。
	for _, query := range []string{"SELECT count", "SELECT .* FROM"} {
		mock.ExpectQuery(query+".*status = .*user_id = 0 OR review_status = ").
			WithArgs(model.SkillStatusOn, model.SkillReviewPublished).
			WillReturnRows(sqlmock.NewRows([]string{"id"}))
	}
	if _, _, err := model.GetSkills(model.SkillFilter{PublicVisible: true}, &common.PageInfo{}); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"SELECT count", "SELECT .* FROM"} {
		mock.ExpectQuery(query+".*skill.status = .*skill.user_id = 0 OR skill.review_status = ").
			WithArgs(42, 42, model.SkillStatusOn, model.SkillReviewPublished).
			WillReturnRows(sqlmock.NewRows([]string{"id"}))
	}
	if _, _, err := model.GetFavoriteSkills(42, "", "", &common.PageInfo{}); err != nil {
		t.Fatal(err)
	}
	// 新轮播的来源 ID 和历史 /watch/{id} 都要过滤已下架及已删除作品。
	mock.ExpectQuery("SELECT .* FROM .banner. WHERE .*source_work_id IN .*FROM .work. WHERE status = .*deleted_at.*link_url.*REGEXP.*FROM .work. WHERE status = .*deleted_at").
		WithArgs(model.BannerHome, model.ContentStatusOn, sqlmock.AnyArg(), sqlmock.AnyArg(), model.WorkStatusPublished, model.WorkStatusPublished).
		WillReturnRows(sqlmock.NewRows([]string{"id"}))
	if _, err := model.GetActiveBanners(); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"SELECT count", "SELECT .* FROM"} {
		mock.ExpectQuery(query+".*work_id IN .*FROM .work. WHERE status = .*deleted_at").
			WithArgs(12, model.WorkStatusPublished, model.CampaignEntryApproved).
			WillReturnRows(sqlmock.NewRows([]string{"id"}))
	}
	if _, _, err := model.GetPublicCampaignEntries(12, "", &common.PageInfo{}); err != nil {
		t.Fatal(err)
	}
}

func TestWorkSharingPolicy(t *testing.T) {
	if show, open, msg := normalizeWorkSharing(nil, nil); show != nil || open != nil || msg != "" {
		t.Fatal("缺省不能自动公开过程或模板")
	}
	no, clone := false, 1
	if _, _, msg := normalizeWorkSharing(&no, &clone); msg == "" {
		t.Fatal("不能一边隐藏过程一边开放做同款")
	}
	if show, open, msg := normalizeWorkSharing(nil, &clone); show == nil || !*show || open == nil || *open != 1 || msg != "" {
		t.Fatal("旧客户端只传开源应兼容")
	}
	if _, open, msg := normalizeWorkSharing(&no, nil); open == nil || *open != 0 || msg != "" {
		t.Fatal("关闭制作过程应同步关闭做同款")
	}
}
