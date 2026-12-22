package model

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/gorm"
)

func TestProjectPurgeNewBatchAndDeadline(t *testing.T) {
	now := time.Now().Unix()
	r := projectPurgeRequest{cutoff: now - 86400, batch: "new"}
	original := Project{TrashPolicy: projectTrashPolicy, TrashBatch: "new", TrashExpiresAt: now - 1, DeletedAt: gorm.DeletedAt{Time: time.Unix(now-90000, 0), Valid: true}}
	if !r.due(original) {
		t.Fatal("new eligible project skipped")
	}
	for _, modify := range []func(*Project){
		func(p *Project) { p.TrashPolicy = 0 },
		func(p *Project) { p.TrashExpiresAt = 0 },
		func(p *Project) { p.TrashExpiresAt = now + 240 },
		func(p *Project) { p.DeletedAt.Valid = false },
		func(p *Project) { p.DeletedAt.Time = time.Unix(now, 0) },
		func(p *Project) { p.TrashBatch = "another" },
	} {
		p := original
		modify(&p)
		if r.due(p) {
			t.Fatalf("ineligible project selected: %+v", p)
		}
	}
}

func TestProjectPurgeOnlyRebindsVerifiedMedia(t *testing.T) {
	db, m := trackingDB(t)
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .asset. .*media_purge_proof=SHA2.*FOR UPDATE").WithArgs(5, 9).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(9))
	m.ExpectExec("UPDATE .asset. SET .media_purge_proof.=SHA2.*user_id=.*team_id=").WithArgs(9, 20, 0).
		WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectCommit()
	err := db.Transaction(func(tx *gorm.DB) error {
		ids, err := lockProjectMediaProofs(tx, []int{5, 9})
		if err != nil {
			return err
		}
		if len(ids) != 1 || ids[0] != 9 {
			t.Fatalf("unverified media selected: %v", ids)
		}
		return refreshProjectMediaProofs(tx, ids, 20, 0)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestProjectSourceRequiresOwnedRegisteredOrigin(t *testing.T) {
	p := Project{Id: 1, UserId: 7, TeamId: 11}
	a := Asset{Id: 15, UserId: 7, TeamId: 11, ProjectId: 1, OriginProjectId: 1, FileId: 20, RetentionPolicy: 1, Source: AssetSourceGenerated}
	if !removableProjectSource(a, 7, p) || removableProjectSource(a, 8, p) {
		t.Fatal("ownership mismatch")
	}
	for _, modify := range []func(*Asset){
		func(a *Asset) { a.OriginProjectId = 0 },
		func(a *Asset) { a.OriginProjectId = 13 },
		func(a *Asset) { a.RetentionPolicy = 0 },
		func(a *Asset) { a.TeamId = 3 },
		func(a *Asset) { a.UserId = 8 },
		func(a *Asset) { a.SourceRemovedAt = 3 },
		func(a *Asset) { a.FileId = 0 },
		func(a *Asset) { a.LibraryCategory = "scene" },
		func(a *Asset) { a.Purpose = "auxiliary" },
		func(a *Asset) { a.DeletedAt.Valid = true },
	} {
		b := a
		modify(&b)
		if removableProjectSource(b, 7, p) {
			t.Fatalf("removed unrelated or protected source: %+v", b)
		}
	}
}

func TestProjectPurgePreviewNoWritesAndStaleConfirmation(t *testing.T) {
	if !errors.Is(ConfirmProjectPurge(context.Background(), 1, 0, 7, "", false), ErrProjectPurgeChanged) {
		t.Fatal("accepted missing revision")
	}
	db, m := trackingDB(t)
	for _, preview := range []bool{true, false} {
		m.ExpectBegin()
		expectPurgeProject(m, 1, "batch")
		expectPurgeCanvas(m, 0, "", false)
		for _, table := range []string{"work", "screenplay", "storage_reservation", "generation_task", "generation_batch", "media_job", "compose_job", "canvas_timeline"} {
			m.ExpectQuery("SELECT .* FROM ." + table + ". .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"1"}))
		}
		m.ExpectQuery("SELECT .* FROM .asset. .*project_id=.*FOR UPDATE").WithArgs(7).
			WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "team_id", "library_category"}).AddRow(102, 1, 0, "scene").AddRow(103, 1, 0, ""))
		for _, table := range []string{"project_comment", "series_bible"} {
			m.ExpectQuery("SELECT .* FROM ." + table + ". .*project_id IN .*FOR UPDATE").WithArgs(7).WillReturnRows(sqlmock.NewRows([]string{"id", "user_id"}))
		}
		if preview {
			m.ExpectCommit()
		} else {
			m.ExpectRollback()
		}
		r := projectPurgeRequest{preview: preview, revision: "stale"}
		err := db.Transaction(func(tx *gorm.DB) error { return r.execute(tx, 1, 0, 7) })
		if preview && (err != nil || r.plan.Total != 2 || r.plan.Library != 1 || r.plan.InUse != 1 || r.plan.Unused != 0 || len(r.plan.Revision) != 64) {
			t.Fatalf("preview %v: %+v", err, r.plan)
		}
		if !preview && !errors.Is(err, ErrProjectPurgeChanged) {
			t.Fatalf("confirmation: %v", err)
		}
	}
}

func expectPurgeProject(m sqlmock.Sqlmock, owner int, batch string) {
	m.ExpectQuery("SELECT .* FROM .project. WHERE id=.*team_id=.*deleted_at IS NOT NULL.*FOR UPDATE").
		WithArgs(7, 0).WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "team_id", "trash_batch", "deleted_at"}).AddRow(7, owner, 0, batch, time.Now()))
}

func expectPurgeCanvas(m sqlmock.Sqlmock, owner int, batch string, trashed bool) {
	rows := sqlmock.NewRows([]string{"id", "user_id", "deleted_at", "trash_batch"})
	if owner > 0 {
		if trashed {
			rows.AddRow(13, owner, time.Now(), batch)
		} else {
			rows.AddRow(13, owner, nil, batch)
		}
	}
	m.ExpectQuery("SELECT .* FROM .canvas. WHERE project_id=.*FOR UPDATE").WithArgs(7).WillReturnRows(rows)
}

func TestProjectPurgeOwnershipAndRecovery(t *testing.T) {
	for _, tc := range []struct {
		name            string
		owner           int
		project, canvas string
		canvasOwner     int
		deleted         bool
		want            error
	}{
		{"other user", 3, "batch", "", 0, false, ErrNotFound},
		{"legacy", 1, "", "", 0, false, ErrProjectPurgeBlocked},
		{"individual trash", 1, "batch", "", 1, true, ErrProjectPurgeBlocked},
		{"old batch", 1, "batch", "older", 1, true, ErrProjectPurgeBlocked},
		{"restored", 1, "batch", "batch", 1, false, ErrProjectPurgeBlocked},
		{"other canvas author", 1, "batch", "batch", 2, true, ErrProjectPurgeBlocked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, m := trackingDB(t)
			m.ExpectBegin()
			expectPurgeProject(m, tc.owner, tc.project)
			if tc.canvasOwner != 0 {
				expectPurgeCanvas(m, tc.canvasOwner, tc.canvas, tc.deleted)
			}
			m.ExpectRollback()
			err := db.Transaction(func(tx *gorm.DB) error { return purgeDeletedProject(tx, 1, 0, 7) })
			if !errors.Is(err, tc.want) {
				t.Fatalf("want %v, got %v", tc.want, err)
			}
		})
	}
}

func TestProjectPurgeRejectsViewer(t *testing.T) {
	db, m := trackingDB(t)
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .team_member. WHERE .*team_id = .*user_id = .*FOR UPDATE").
		WithArgs(9, 1).WillReturnRows(sqlmock.NewRows([]string{"role", "permission"}).AddRow(TeamRoleMember, TeamPermViewer))
	m.ExpectRollback()
	err := db.Transaction(func(tx *gorm.DB) error { return purgeDeletedProject(tx, 1, 9, 7) })
	if !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestProjectPurgeBlocksLinkedWork(t *testing.T) {
	db, m := trackingDB(t)
	m.ExpectBegin()
	expectPurgeProject(m, 1, "batch")
	expectPurgeCanvas(m, 1, "batch", true)
	m.ExpectQuery("SELECT .* FROM .work. WHERE .*project_id=.*canvas_id IN .*source_canvas_id IN .*FOR UPDATE").
		WithArgs(7, 13, 13).WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))
	m.ExpectRollback()
	err := db.Transaction(func(tx *gorm.DB) error { return purgeDeletedProject(tx, 1, 0, 7) })
	if !errors.Is(err, ErrProjectPurgeBlocked) {
		t.Fatal(err)
	}
}

func TestProjectPurgeRetainsStandaloneAssets(t *testing.T) {
	db, m := trackingDB(t)
	m.ExpectBegin()
	expectPurgeProject(m, 1, "batch")
	expectPurgeCanvas(m, 0, "", false)
	for _, table := range []string{"work", "screenplay", "storage_reservation", "generation_task", "generation_batch", "media_job", "compose_job", "canvas_timeline"} {
		m.ExpectQuery("SELECT .* FROM ." + table + ". .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"1"}))
	}
	m.ExpectQuery("SELECT .* FROM .asset. .*project_id=.*FOR UPDATE").WithArgs(7).
		WillReturnRows(sqlmock.NewRows([]string{"user_id", "team_id"}).AddRow(1, 0).AddRow(1, 0))
	for _, table := range []string{"project_comment", "series_bible"} {
		m.ExpectQuery("SELECT .* FROM ." + table + ". .*project_id IN .*FOR UPDATE").WithArgs(7).WillReturnRows(sqlmock.NewRows([]string{"id", "user_id"}))
	}
	m.ExpectExec("UPDATE .asset. SET .origin_project_id.=CASE.*origin_project_name.*project_id.=. WHERE project_id=.*user_id=.*team_id=.").WithArgs(7, 7, "", 0, 7, 1, 0).WillReturnResult(sqlmock.NewResult(0, 2))
	m.ExpectQuery("SELECT .* FROM .project. WHERE .*trash_batch=.*FOR UPDATE").WithArgs(7, 0, 1, "batch").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(7))
	m.ExpectExec("DELETE FROM .project. WHERE .*team_id=.*user_id=.*deleted_at IS NOT NULL AND trash_batch=.").WithArgs(7, 0, 1, "batch").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectQuery("SELECT .* FROM .project. WHERE id IN ").WithArgs(7).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	m.ExpectExec("UPDATE .storage_file_ref. SET .* WHERE owner_type = .*owner_id = ").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectExec("INSERT INTO .storage_change.").WillReturnResult(sqlmock.NewResult(6, 1))
	m.ExpectCommit()
	if err := db.Transaction(func(tx *gorm.DB) error { return purgeDeletedProject(tx, 1, 0, 7) }); err != nil {
		t.Fatal(err)
	}
}

func TestProjectPurgeRejectsCrossSpaceAssets(t *testing.T) {
	db, m := trackingDB(t)
	m.ExpectBegin()
	expectPurgeProject(m, 1, "batch")
	expectPurgeCanvas(m, 0, "", false)
	for _, table := range []string{"work", "screenplay", "storage_reservation", "generation_task", "generation_batch", "media_job", "compose_job", "canvas_timeline"} {
		m.ExpectQuery("SELECT .* FROM ." + table + ". .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"1"}))
	}
	m.ExpectQuery("SELECT .* FROM .asset. .*project_id=.*FOR UPDATE").WithArgs(7).
		WillReturnRows(sqlmock.NewRows([]string{"user_id", "team_id"}).AddRow(1, 6))
	m.ExpectRollback()
	err := db.Transaction(func(tx *gorm.DB) error { return purgeDeletedProject(tx, 1, 0, 7) })
	if !errors.Is(err, ErrProjectPurgeBlocked) {
		t.Fatal(err)
	}
}

func TestProjectPurgeRetiresOnlyTargetBindings(t *testing.T) {
	db, m := trackingDB(t)
	m.ExpectBegin()
	for _, table := range []string{"project_comment", "series_bible", "canvas_chat", "shot_review"} {
		m.ExpectQuery("SELECT .* FROM ." + table + ". .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id"}))
	}
	for _, child := range []struct {
		table string
		id    int
	}{{"canvas_version", 27}, {"canvas_timeline", 43}, {"canvas", 13}} {
		m.ExpectQuery("SELECT .* FROM ." + child.table + ". .*FOR UPDATE").WithArgs(13).WillReturnRows(sqlmock.NewRows([]string{"id", "user_id"}).AddRow(child.id, 1))
		m.ExpectQuery("SELECT .* FROM ."+child.table+". .*FOR UPDATE").WithArgs(13, 1, child.id).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(child.id))
		if child.table == "canvas" {
			m.ExpectQuery("SELECT .* FROM .work. .*source_canvas_id IN .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}))
		}
		m.ExpectExec("DELETE FROM ."+child.table+". WHERE .*user_id=.*id IN ").WithArgs(13, 1, child.id).WillReturnResult(sqlmock.NewResult(0, 1))
		m.ExpectQuery("SELECT .* FROM ." + child.table + ". WHERE id IN ").WithArgs(child.id).WillReturnRows(sqlmock.NewRows([]string{"id"}))
		m.ExpectExec("UPDATE .storage_file_ref. SET .* WHERE owner_type = .*owner_id = ").WithArgs(false, sqlmock.AnyArg(), child.table, child.id).WillReturnResult(sqlmock.NewResult(0, 1))
		m.ExpectExec("INSERT INTO .storage_change.").WillReturnResult(sqlmock.NewResult(9, 1))
		m.ExpectExec("DELETE FROM .storage_coverage. WHERE owner_type=.*owner_id IN ").WithArgs(child.table, child.id).WillReturnResult(sqlmock.NewResult(0, 1))
	}
	m.ExpectCommit()
	err := db.Transaction(func(tx *gorm.DB) error { return purgeProjectChildren(tx, &Project{Id: 7, UserId: 1}, []int{13}) })
	if err != nil {
		t.Fatal(err)
	}
}
