package controller

import (
	"context"
	"easytv-api/model"
	"errors"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
	"strings"
	"testing"
)

func TestProjectMovePreviewThenConcurrentChange(t *testing.T) {
	m := publicationMock(t)
	ctx := context.Background()
	expect := func(size int, cover string) {
		m.ExpectBegin()
		m.ExpectQuery("SELECT .* FROM .project.").WithArgs(9, 2).WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "team_id", "cover_url"}).AddRow(9, 2, 7, cover))
		m.ExpectQuery("SELECT .* FROM .canvas.").WillReturnRows(sqlmock.NewRows([]string{"id"}))
		m.ExpectQuery("SELECT .* FROM .generation_task.").WillReturnRows(sqlmock.NewRows([]string{"id"}))
		m.ExpectQuery("SELECT .project_id. FROM .storage_reservation. WHERE .*ORDER BY project_id").WillReturnRows(sqlmock.NewRows([]string{"project_id"}))
		for _, table := range []string{"generation_batch", "media_job", "compose_job"} {
			m.ExpectQuery("SELECT .* FROM ." + table + ".").WillReturnRows(sqlmock.NewRows([]string{"id"}))
		}
		m.ExpectQuery("SELECT .* FROM .asset.").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "team_id", "project_id", "size"}).AddRow(20, 2, 7, 9, size))
	}
	expect(42, "")
	m.ExpectCommit()
	plan, err := model.ProjectMove(ctx, 2, 9, 0, "", true)
	if err != nil || !plan.CanMove || plan.AdditionalBytes != 42 || plan.Revision == "" {
		t.Fatalf("preview=%+v err=%v", plan, err)
	}
	expect(43, "")
	m.ExpectRollback()
	if _, err := model.ProjectMove(ctx, 2, 9, 0, plan.Revision, false); !errors.Is(err, model.ErrProjectMoveChanged) {
		t.Fatal(err)
	}
	expect(42, "/upload/missing")
	m.ExpectRollback()
	if _, err := model.ProjectMove(ctx, 2, 9, 0, "", false); !errors.Is(err, model.ErrProjectMoveBlocked) {
		t.Fatal(err)
	}
	expect(42, "")
	m.ExpectQuery("SELECT .* FROM .asset. WHERE .*team_id=.*user_id<>.*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	m.ExpectExec("UPDATE .project.").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectExec("UPDATE .asset.").WillReturnResult(sqlmock.NewResult(0, 0))
	m.ExpectRollback()
	if _, err := model.ProjectMove(ctx, 2, 9, 0, plan.Revision, false); !errors.Is(err, model.ErrProjectMoveChanged) {
		t.Fatal(err)
	}
}

func TestProjectMoveRechecksRole(t *testing.T) {
	m := publicationMock(t)
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .team_member. .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id", "permission"}).AddRow(1, "viewer"))
	m.ExpectRollback()
	if _, err := model.ProjectMove(context.Background(), 2, 9, 7, "", false); !errors.Is(err, model.ErrProjectMoveBlocked) {
		t.Fatal(err)
	}
}

func TestCopyCurrentProjectRechecksPolicyAndRollsBack(t *testing.T) {
	m := publicationMock(t)
	ctx := context.Background()
	graph := `{"nodes":[{"data":{"assetId":14,"taskId":123}}]}`
	timeline := `{"bgm_asset_id":14}`
	access := func(policy string, write bool) {
		sql := "SELECT .* FROM .team_member. JOIN team"
		if write {
			sql += ".*FOR UPDATE"
		}
		m.ExpectQuery(sql).WillReturnRows(sqlmock.NewRows([]string{"team_id", "asset_copy_policy", "role"}).AddRow(7, policy, "member"))
	}
	docs := func() {
		m.ExpectQuery("SELECT .* FROM .project.").WithArgs(9, 2).WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "team_id", "name"}).AddRow(9, 2, 7, "project"))
		m.ExpectQuery("SELECT .* FROM .canvas. ").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "graph", "version", "share_enabled", "share_token"}).AddRow(11, 2, graph, 3, true, "old"))
		m.ExpectQuery("SELECT .* FROM .canvas_version.").WillReturnRows(sqlmock.NewRows([]string{"id", "canvas_id", "version", "graph"}).AddRow(12, 11, 2, `{"nodes":[{"data":{"assetId":999}}]}`))
		m.ExpectQuery("SELECT .* FROM .canvas_timeline.").WillReturnRows(sqlmock.NewRows([]string{"id", "canvas_id", "version", "data"}).AddRow(13, 11, 2, timeline))
		for _, table := range []string{"generation_task", "storage_reservation", "generation_batch", "media_job", "compose_job"} {
			m.ExpectQuery("SELECT .* FROM ." + table + ".").WillReturnRows(sqlmock.NewRows([]string{"id"}))
		}
		m.ExpectQuery("SELECT .* FROM .asset.").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "team_id", "project_id", "url"}).AddRow(14, 2, 7, 9, "/upload/own"))
	}
	if _, err := model.CopyCurrentProject(ctx, 2, 9, 0, ""); !errors.Is(err, model.ErrProjectMoveChanged) {
		t.Fatal(err)
	}
	m.ExpectBegin()
	docs()
	access("allow", false)
	m.ExpectCommit()
	plan, err := model.ProjectMove(ctx, 2, 9, 0, "", true)
	if err != nil || plan.CanMove || !plan.CanCopyCurrent || len(plan.Blockers) != 1 || plan.Blockers[0].Version != 2 {
		t.Fatalf("plan=%+v err=%v", plan, err)
	}
	m.ExpectBegin()
	access("internal", true)
	docs()
	m.ExpectRollback()
	if _, err := model.CopyCurrentProject(ctx, 2, 9, 0, plan.Revision); !errors.Is(err, model.ErrProjectMoveBlocked) {
		t.Fatalf("revoked access: %v", err)
	}
	for _, fail := range []bool{true, false} {
		m.ExpectBegin()
		access("allow", true)
		docs()
		m.ExpectExec("INSERT INTO .project.").WillReturnResult(sqlmock.NewResult(25, 1))
		m.ExpectQuery("SELECT .* FROM .asset. .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "team_id", "project_id", "url"}).AddRow(14, 2, 7, 9, "/upload/own"))
		m.ExpectQuery("SELECT .* FROM .asset. .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}))
		m.ExpectExec("INSERT INTO .asset.").WillReturnResult(sqlmock.NewResult(24, 1))
		m.ExpectQuery("SELECT .* FROM .canvas. .*deleted_at.*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "graph", "share_enabled", "share_token"}).AddRow(11, 2, graph, true, "old"))
		m.ExpectExec("INSERT INTO .canvas. ").WithArgs(2, 25, "", `{"nodes":[{"data":{"assetId":24}}]}`, 1, "", false, "", sqlmock.AnyArg(), sqlmock.AnyArg(), nil, "").WillReturnResult(sqlmock.NewResult(26, 1))
		last := m.ExpectExec("INSERT INTO .canvas_timeline.").WithArgs(26, 2, `{"bgm_asset_id":24}`, 1, sqlmock.AnyArg(), false, 0, 0)
		writeErr := errors.New("timeline write failed")
		if fail {
			last.WillReturnError(writeErr)
			m.ExpectRollback()
		} else {
			last.WillReturnResult(sqlmock.NewResult(27, 1))
			m.ExpectCommit()
		}
		created, err := model.CopyCurrentProject(ctx, 2, 9, 0, plan.Revision)
		if (fail && !errors.Is(err, writeErr)) || (!fail && (err != nil || created.CopiedProjectId != 25)) {
			t.Fatalf("copy=%+v err=%v", created, err)
		}
	}
}

func TestSharedDraftCannotReenableAfterLeaving(t *testing.T) {
	m := publicationMock(t)
	for _, create := range []bool{true, false} {
		m.ExpectBegin()
		m.ExpectQuery("SELECT .* FROM .team_member. .*FOR UPDATE").WithArgs(7, 2).WillReturnRows(sqlmock.NewRows([]string{"id"}))
		m.ExpectRollback()
		s := &model.Skill{UserId: 2, TeamId: 7, Shared: 1}
		var err error
		if create {
			err = s.Insert()
		} else {
			err = model.SaveSkillDraft(s, map[string]any{"team_id": 7, "shared": 1})
		}
		if !errors.Is(err, model.ErrNotTeamMember) {
			t.Fatal(err)
		}
	}
}

func TestWithdrawNeverUnpublishesApprovedVersion(t *testing.T) {
	m := publicationMock(t)
	expectSkillState(m, model.SkillReviewPublished)
	got := skillResponse(func(c *gin.Context) {
		c.Request.URL.RawQuery = "target=pending&pending_version_id=33"
		WithdrawMySkill(c)
	}, "")
	if !strings.Contains(got, "请刷新后重试") {
		t.Fatal(got)
	}
}
