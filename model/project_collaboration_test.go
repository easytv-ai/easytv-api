package model

import (
	"errors"
	"testing"
	"time"

	"easytv-api/common"
	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/gorm"
)

func TestProjectRecoveryIncludesEveryDeletedCanvasOfOwner(t *testing.T) {
	m := useEnrollmentDB(t)
	DB = DB.Session(&gorm.Session{SkipHooks: true})
	for _, legacyOnly := range []bool{true, false} {
		m.ExpectBegin()
		state := "deleted_at IS NOT NULL"
		if legacyOnly {
			state = "deleted_at. IS NULL"
		}
		m.ExpectQuery("SELECT .* FROM .project. WHERE .*user_id = .*team_id = .*"+state+".* FOR UPDATE").WithArgs(7, 1, 0).
			WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "trash_batch"}).AddRow(7, 1, "current"))
		if !legacyOnly {
			m.ExpectExec("UPDATE .project. SET .*trash_assets.=").WillReturnResult(sqlmock.NewResult(0, 1))
		}
		m.ExpectExec("UPDATE .canvas. SET .*share_enabled.*share_token.*trash_batch.* WHERE .*project_id = .*user_id = .*deleted_at IS NOT NULL$").
			WithArgs(nil, false, "", "", 7, 1).WillReturnResult(sqlmock.NewResult(0, 2))
		m.ExpectCommit()
		var r ProjectRecovery
		var err error
		if legacyOnly {
			r, err = RecoverLegacyCanvases(1, 0, 7)
		} else {
			r, err = RestoreProjectInSpace(1, 0, 1, 7)
		}
		if err != nil || r.Restored != 2 {
			t.Fatalf("legacyOnly=%v recovery %+v, err %v", legacyOnly, r, err)
		}
	}
}

func TestAttachLatestCanvasSeparatesHistoricalCanvases(t *testing.T) {
	m := useEnrollmentDB(t)
	m.ExpectQuery("SELECT .* FROM .canvas. WHERE project_id IN").WillReturnRows(sqlmock.NewRows([]string{"id", "project_id", "user_id", "deleted_at"}).
		AddRow(11, 7, 1, time.Now()).AddRow(12, 7, 2, time.Now()).AddRow(13, 7, 1, nil).AddRow(14, 7, 1, nil))
	p := &Project{Id: 7, UserId: 1}
	attachLatestCanvas([]*Project{p})
	if p.CanvasId != 13 || p.LegacyCanvases != 1 || p.CanvasCount != 2 {
		t.Fatalf("incorrect canvas summary %+v", p)
	}
}

func TestProjectTeamTrashRequiresExplicitManagedView(t *testing.T) {
	m := useEnrollmentDB(t)
	for _, managed := range []bool{false, true} {
		condition := "team_id = .*deleted_at IS NOT NULL.*user_id = "
		if managed {
			condition = "team_id = .*deleted_at IS NOT NULL.*EXISTS .*team_member.*m.team_id=project.team_id.*m.user_id=.*m.role='owner'.*m.permission='admin'"
		}
		m.ExpectQuery("SELECT count.* FROM .project. WHERE .*" + condition).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(0))
		m.ExpectQuery("SELECT .* FROM .project. WHERE .*" + condition + ".*ORDER BY deleted_at").WillReturnRows(sqlmock.NewRows([]string{"id"}))
		if _, _, err := ListTrashProjects(2, 7, managed, &common.PageInfo{Page: 1, PageSize: 10}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestProjectTeamPeerSourcesOnlyArchive(t *testing.T) {
	db, m := trackingDB(t)
	p := Project{Id: 7, UserId: 1, TeamId: 9, Name: "team"}
	a := Asset{Id: 21, UserId: 2, TeamId: 9, ProjectId: 7, Source: AssetSourceGenerated, FileId: 8}
	if !projectSourceInSpace(p, a.UserId, a.TeamId) || projectSourceInSpace(p, a.UserId, 3) ||
		projectSourceInSpace(Project{UserId: 1}, 2, 0) || projectSourceInSpace(p, 0, 9) {
		t.Fatal("invalid source ownership")
	}
	if removableProjectSource(a, 1, p) || removableProjectSource(a, 2, p) {
		t.Fatal("peer source entered permanent cleanup")
	}
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .asset. WHERE .*team_id=.*user_id<>.*project_id=.*generation_task.*FOR UPDATE").
		WithArgs(9, 1, 7, 7).WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "team_id", "project_id"}).
		AddRow(21, 2, 9, 7).AddRow(22, 2, 9, 0))
	m.ExpectExec("UPDATE .asset. SET .last_unreferenced_at.=CASE.*source_remove_reason='expired'.*GREATEST.*origin_project_id.=CASE.*origin_project_name.*project_id.=. WHERE .*user_id=.*team_id=.*project_id=.*id IN ").
		WithArgs(sqlmock.AnyArg(), 7, 7, "team", 0, 2, 9, 7, 22).WillReturnResult(sqlmock.NewResult(0, 2))
	m.ExpectCommit()
	if err := db.Transaction(func(tx *gorm.DB) error { return archiveProjectPeers(tx, p) }); err != nil {
		t.Fatal(err)
	}
}

func TestProjectPurgeOnlyRetiredPeerComments(t *testing.T) {
	for _, retired := range []bool{false, true} {
		db, m := trackingDB(t)
		m.ExpectBegin()
		m.ExpectQuery("SELECT .*deleted_at IS NOT NULL.* AS retired FROM .project_comment. WHERE .*project_id IN .*FOR UPDATE").
			WithArgs(7).WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "retired"}).AddRow(3, 2, retired))
		if retired {
			m.ExpectExec("DELETE FROM .project_comment. WHERE .*project_id IN .*user_id=.* OR deleted_at IS NOT NULL.*id IN ").
				WithArgs(7, 1, 3).WillReturnResult(sqlmock.NewResult(0, 1))
			m.ExpectQuery("SELECT .* FROM .series_bible. .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id"}))
			m.ExpectCommit()
		} else {
			m.ExpectRollback()
		}
		err := db.Transaction(func(tx *gorm.DB) error { return purgeProjectChildren(tx, &Project{Id: 7, UserId: 1, TeamId: 9}, nil) })
		if retired && err != nil || !retired && !errors.Is(err, ErrProjectPurgeBlocked) {
			t.Fatalf("retired=%v err=%v", retired, err)
		}
	}
}

func TestProjectCoverDropsMovedAndExpiredSources(t *testing.T) {
	m := useEnrollmentDB(t)
	m.ExpectQuery("SELECT .* FROM .*SELECT src_id, src_owner, src_team, MAX.*src_team=asset.team_id.*source_remove_reason.*expired.*candidate.*JOIN asset").
		WillReturnRows(sqlmock.NewRows([]string{"project_id", "user_id", "team_id", "id", "type", "url"}).
			AddRow(7, 1, 9, 22, "image", "/other-team").AddRow(8, 1, 0, 23, "image", "/own"))
	m.ExpectQuery("SELECT .* FROM .canvas. JOIN project p ON .*p.user_id=canvas.user_id").
		WillReturnRows(sqlmock.NewRows([]string{"project_id", "user_id", "team_id", "thumbnail_url"}).AddRow(7, 1, 9, "/other-team-thumb"))
	projects := []*Project{{Id: 7, UserId: 1}, {Id: 8, UserId: 1}}
	attachProjectCovers(projects)
	if projects[0].CoverUrl != "" || projects[1].CoverUrl != "/own" {
		t.Fatal("cover scope mismatch")
	}
}

func TestProjectMoveRequiresVerifiedLegacyOrigin(t *testing.T) {
	scan := newProjectMoveScan(Project{Id: 7, UserId: 2}, 9)
	scan.results[3] = true
	scan.outputTasks[3] = GenerationTask{Id: 15, ResultUrl: "/own"}
	a := Asset{Id: 3, UserId: 2, Source: AssetSourceGenerated, Url: "/own"}
	if !scan.ownsSource(a) || !scan.matchesTask(a) {
		t.Fatal("missing legacy association")
	}
	a.ProjectId = 6
	if scan.ownsSource(a) {
		t.Fatal("result pointer overrode another project's ownership")
	}
	a.ProjectId = 7
	a.OriginProjectId = 6
	if scan.ownsSource(a) {
		t.Fatal("inconsistent origin allowed")
	}
	a.TaskId = 14
	if scan.matchesTask(a) {
		t.Fatal("wrong task accepted")
	}
	a.TaskId = 15
	a.Url = "/other"
	if scan.matchesTask(a) {
		t.Fatal("wrong file accepted")
	}
}
