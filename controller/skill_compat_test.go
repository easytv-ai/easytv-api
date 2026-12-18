package controller

import (
	"strings"
	"testing"

	"easytv-api/model"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
)

func TestSkillWithdrawGuardsBothVersions(t *testing.T) {
	m := publicationMock(t)
	current := func() {
		m.ExpectQuery("SELECT .* FROM .skill. WHERE").WillReturnRows(sqlmock.NewRows(
			[]string{"id", "user_id", "status", "review_status", "published_version_id", "pending_version_id"},
		).AddRow(9, 2, 1, 1, 10, 11))
	}
	for _, query := range []string{"", "target=pending", "target=pending&pending_version_id=0",
		"target=published&published_version_id=9&pending_version_id=11",
		"target=published&published_version_id=10&pending_version_id=0"} {
		current()
		got := skillResponse(func(c *gin.Context) {
			c.Request.URL.RawQuery = query
			WithdrawMySkill(c)
		}, "")
		if !strings.Contains(got, "刷新") {
			t.Fatalf("stale author action %s: %s", query, got)
		}
	}
	for _, body := range []string{
		`{"action":"unpublish"}`,
		`{"action":"unpublish","published_version_id":9,"pending_version_id":11}`,
		`{"action":"unpublish","published_version_id":10,"pending_version_id":0}`,
	} {
		current()
		if got := skillResponse(AdminReviewSkill, body); !strings.Contains(got, "刷新") {
			t.Fatalf("stale admin action %s: %s", body, got)
		}
	}
	expectSkillState(m, model.SkillReviewPublished)
	m.ExpectBegin()
	m.ExpectExec("UPDATE .*skill.* SET .*published_version_id.*review_revision.*WHERE .*COALESCE").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectCommit()
	if got := skillResponse(func(c *gin.Context) {
		c.Request.URL.RawQuery = "target=published&published_version_id=0&pending_version_id=0"
		WithdrawMySkill(c)
	}, ""); !strings.Contains(got, `"success":true`) {
		t.Fatal(got)
	}
}

func TestSkillLegacyOffAndSharedPrivateDraft(t *testing.T) {
	off := model.Skill{Id: 9, UserId: 2, Status: model.SkillStatusOff, ReviewStatus: model.SkillReviewPublished}
	if !off.Editable() || off.PublicVisible() {
		t.Fatal("legacy off-shelf skill must be editable but not public")
	}
	m := publicationMock(t)
	for _, unpublish := range []bool{false, true} {
		s := model.Skill{Id: 9, UserId: 2, Status: 1, ReviewStatus: 1, Shared: 1, TeamId: 8,
			Title: "team V1", PendingVersionId: 2, DraftVersionId: 3, ReviewRemark: "private"}
		if unpublish {
			s.PublishedVersionId = 1
		}
		fields := map[string]any{"review_status": model.SkillReviewRejected}
		m.ExpectBegin()
		m.ExpectExec("UPDATE .*skill.* SET .*pending_version_id.*review_revision.*WHERE .*COALESCE").WillReturnResult(sqlmock.NewResult(0, 1))
		m.ExpectCommit()
		if err := model.CloseSkillReview(&s, fields, unpublish); err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{"title", "guide", "graph", "cover_url", "draft_version_id", "shared"} {
			if _, ok := fields[k]; ok {
				t.Fatalf("private draft leaked to shared field %s: %v", k, fields)
			}
		}
		s.PublicView()
		if s.Title != "team V1" || s.ReviewRemark != "" || s.PendingVersionId != 0 || s.DraftVersionId != 0 {
			t.Fatalf("team metadata leaked: %+v", s)
		}
	}
}
