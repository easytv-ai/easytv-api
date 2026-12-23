package model

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/gorm"
)

func TestProjectPurgeNewBatchAndDeadline(t *testing.T) {
	now := time.Now().Unix()
	r := projectPurgeRequest{cutoff: now - 86400, batch: strings.Repeat("A", 32), policy: projectTrashPolicy, expires: now - 1}
	original := Project{TrashPolicy: projectTrashPolicy, TrashBatch: r.batch, TrashExpiresAt: now - 1, DeletedAt: gorm.DeletedAt{Time: time.Unix(now-90000, 0), Valid: true}}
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

func executeDueProject(tx *gorm.DB, user, team, id int) error {
	r := projectPurgeRequest{batch: strings.Repeat("A", 32), policy: projectTrashPolicy, cutoff: time.Now().Unix() - 86400, expires: 100}
	return r.execute(tx, user, team, id)
}

func expectPurgeProject(m sqlmock.Sqlmock, owner int, batch string) {
	if batch == "batch" {
		batch = strings.Repeat("A", 32)
	}
	m.ExpectQuery("SELECT .* FROM .project. WHERE id=.*team_id=.*deleted_at IS NOT NULL.*FOR UPDATE").
		WithArgs(7, 0).WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "team_id", "trash_batch", "deleted_at", "trash_policy", "trash_expires_at"}).AddRow(7, owner, 0, batch, time.Unix(10, 0), projectTrashPolicy, 100))
}

func expectPurgeCanvas(m sqlmock.Sqlmock, owner int, batch string, trashed bool) {
	if batch == "batch" {
		batch = strings.Repeat("A", 32)
	}
	rows := sqlmock.NewRows([]string{"id", "user_id", "project_id", "deleted_at", "trash_batch"})
	if owner > 0 {
		if trashed {
			rows.AddRow(13, owner, 7, time.Now(), batch)
		} else {
			rows.AddRow(13, owner, 7, nil, batch)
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
		{"missing enrollment", 1, "", "", 0, false, ErrProjectPurgeChanged},
		{"later standalone deletion", 1, "batch", "", 1, true, ErrProjectPurgeBlocked},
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
			err := db.Transaction(func(tx *gorm.DB) error { return executeDueProject(tx, 1, 0, 7) })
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
	err := db.Transaction(func(tx *gorm.DB) error { return executeDueProject(tx, 1, 9, 7) })
	if !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestProjectPurgeBlocksUnverifiableWork(t *testing.T) {
	db, m := trackingDB(t)
	m.ExpectBegin()
	expectPurgeProject(m, 1, "batch")
	expectPurgeCanvas(m, 1, "batch", true)
	m.ExpectQuery("SELECT .* FROM .work. WHERE .*project_id=.*canvas_id IN .*source_canvas_id IN .*FOR UPDATE").
		WithArgs(7, 13, 13).WillReturnRows(projectWorkRows().AddRow(0, 1, 7, 13, 0, WorkStatusPublished, 0, false, 0))
	m.ExpectRollback()
	err := db.Transaction(func(tx *gorm.DB) error { return executeDueProject(tx, 1, 0, 7) })
	if !errors.Is(err, ErrProjectPurgeBlocked) {
		t.Fatal(err)
	}
}

func expectFinalProjectRemoval(m sqlmock.Sqlmock) {
	m.ExpectQuery("SELECT .* FROM .project. WHERE .*trash_batch=.*FOR UPDATE").WithArgs(7, 0, 1, strings.Repeat("A", 32)).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(7))
	m.ExpectExec("DELETE FROM .project. WHERE .*team_id=.*user_id=.*deleted_at IS NOT NULL.*AND trash_batch=.").WithArgs(7, 0, 1, strings.Repeat("A", 32)).WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectQuery("SELECT .* FROM .project. WHERE id IN ").WithArgs(7).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	m.ExpectExec("UPDATE .storage_file_ref. SET .* WHERE owner_type = .*owner_id = ").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectExec("INSERT INTO .storage_change.").WillReturnResult(sqlmock.NewResult(6, 1))
}

func TestProjectPurgeRetainsStandaloneAssets(t *testing.T) {
	db, m := trackingDB(t)
	m.ExpectBegin()
	expectPurgeProject(m, 1, "batch")
	expectPurgeCanvas(m, 0, "", false)
	for _, table := range []string{"work", "screenplay", "storage_reservation", "generation_task", "generation_batch", "media_job", "compose_job", "canvas_timeline"} {
		m.ExpectQuery("SELECT .* FROM ." + table + ". .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"1"}))
	}
	m.ExpectQuery("SELECT .* FROM .asset. .*project_id=.*generation_task.*FOR UPDATE").WithArgs(7, 1, 0, 7).
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "team_id", "project_id"}).AddRow(11, 1, 0, 7).AddRow(12, 1, 0, 0))
	for _, table := range []string{"project_comment", "series_bible"} {
		m.ExpectQuery("SELECT .* FROM ." + table + ". .*project_id IN .*FOR UPDATE").WithArgs(7).WillReturnRows(sqlmock.NewRows([]string{"id", "user_id"}))
	}
	m.ExpectExec("UPDATE .asset. SET .last_unreferenced_at.=CASE.*source_removed_at IS NULL.*GREATEST.*origin_project_id.=CASE.*origin_project_name.*project_id.=. WHERE .*user_id=.*team_id=.*project_id=.*id IN ").WithArgs(sqlmock.AnyArg(), 7, 7, "", 0, 1, 0, 7, 12).WillReturnResult(sqlmock.NewResult(0, 2))
	expectFinalProjectRemoval(m)
	m.ExpectCommit()
	if err := db.Transaction(func(tx *gorm.DB) error { return executeDueProject(tx, 1, 0, 7) }); err != nil {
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
	m.ExpectQuery("SELECT .* FROM .asset. .*project_id=.*FOR UPDATE").WithArgs(7, 1, 0, 7).
		WillReturnRows(sqlmock.NewRows([]string{"user_id", "team_id"}).AddRow(1, 6))
	m.ExpectRollback()
	err := db.Transaction(func(tx *gorm.DB) error { return executeDueProject(tx, 1, 0, 7) })
	if !errors.Is(err, ErrProjectPurgeBlocked) {
		t.Fatal(err)
	}
}

func TestProjectPurgeRetiresOnlyTargetBindings(t *testing.T) {
	db, m := trackingDB(t)
	m.ExpectBegin()
	// 项目在第 10 秒回收。第 5 秒单独回收的画布也随本次到期巡检清理。
	expectPurgeProject(m, 1, "batch")
	m.ExpectQuery("SELECT .* FROM .canvas. WHERE project_id=.*FOR UPDATE").WithArgs(7).
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "project_id", "deleted_at", "trash_batch"}).
			AddRow(13, 1, 7, time.Unix(5, 0), ""))
	for _, table := range []string{"work", "screenplay", "storage_reservation", "generation_task", "generation_batch", "media_job", "compose_job", "canvas_timeline", "asset"} {
		m.ExpectQuery("SELECT .* FROM ." + table + ". .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	}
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
	m.ExpectExec("DELETE FROM .storage_file_ref. WHERE owner_type='canvas_draft' AND owner_id IN .* AND active=0").WithArgs(13).WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectExec("UPDATE .asset. SET .* WHERE .*user_id=.*team_id=.*project_id=").WillReturnResult(sqlmock.NewResult(0, 0))
	expectFinalProjectRemoval(m)
	m.ExpectCommit()
	err := db.Transaction(func(tx *gorm.DB) error { return executeDueProject(tx, 1, 0, 7) })
	if err != nil {
		t.Fatal(err)
	}
}

func TestProjectPurgeReasonCodes(t *testing.T) {
	for err, code := range map[error]string{
		ErrPurgePaused: "purge_paused", ErrAssetCheckIncomplete: "verification_pending", ErrProjectPurgeBlocked: "verification_pending",
		projectBlock("locked_timeline"): "locked_timeline", projectBlock("linked_content"): "linked_content", projectBlock("active_task"): "active_task",
		projectBlock("recovery_conflict"): "recovery_conflict", projectBlock("ownership"): "ownership",
	} {
		plan, other := ProjectBlockPlan(err)
		if other != nil || !plan.Blocked || plan.Reason == "" || plan.ReasonCode != code || plan.Revision != "" {
			t.Fatalf("bad reason: %+v err=%v", plan, other)
		}
	}
	if _, err := ProjectBlockPlan(ErrNotFound); !errors.Is(err, ErrNotFound) {
		t.Fatal("disclosed an inaccessible project")
	}
	t.Setenv("PROJECT_MANUAL_PURGE_DISABLED", "true")
	plan, err := PreviewProjectPurge(context.Background(), 1, 0, 7)
	if err != nil || plan.ReasonCode != "purge_paused" {
		t.Fatalf("pause: %+v, %v", plan, err)
	}
	if err := ConfirmProjectPurge(context.Background(), 1, 0, 7, "", true); err != ErrProjectPurgeChanged {
		t.Fatal("missing preview accepted")
	}
}

func TestManualProjectPurgeWhileAssetCleanupPaused(t *testing.T) {
	m := useEnrollmentDB(t)
	t.Setenv("ASSET_PURGE_DISABLED", "true")
	t.Setenv("PROJECT_MANUAL_PURGE_DISABLED", "")
	ctx := context.Background()
	if err := (&projectPurgeRequest{}).run(ctx, 1, 0, 7); !errors.Is(err, ErrPurgePaused) {
		t.Fatalf("automatic cleanup must remain paused: %v", err)
	}

	batch := strings.Repeat("A", 32)
	expectDraft := func() {
		m.ExpectBegin()
		expectEnrollmentPolicy(m, false)
		m.ExpectQuery("SELECT .* FROM .project. WHERE id=.*team_id=.*deleted_at IS NOT NULL").WithArgs(7, 0).
			WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "trash_batch", "deleted_at", "trash_policy"}).
				AddRow(7, 1, batch, time.Unix(10, 0), projectTrashPolicy))
		for _, table := range []string{"canvas", "work", "screenplay", "storage_reservation", "generation_task", "generation_batch", "media_job", "compose_job", "canvas_timeline", "asset", "project_comment", "series_bible"} {
			m.ExpectQuery("SELECT .* FROM ." + table + ". ").WillReturnRows(sqlmock.NewRows([]string{"id"}))
		}
	}
	expectDraft()
	m.ExpectCommit()
	plan, err := PreviewProjectPurge(ctx, 1, 0, 7)
	if err != nil || plan.Blocked || !plan.FilesPaused || len(plan.Revision) != 64 {
		t.Fatalf("preview: %+v, %v", plan, err)
	}
	expectDraft()
	for _, table := range []string{"project_comment", "series_bible"} {
		m.ExpectQuery("SELECT .* FROM ." + table + ". .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	}
	m.ExpectExec("UPDATE .asset. SET .* WHERE .*user_id=.*team_id=.*project_id=").WillReturnResult(sqlmock.NewResult(0, 0))
	m.ExpectQuery("SELECT .* FROM .project. WHERE .*trash_batch=.*FOR UPDATE").WithArgs(7, 0, 1, batch).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(7))
	m.ExpectExec("DELETE FROM .project. WHERE .*deleted_at IS NOT NULL.*AND trash_batch=.").WithArgs(7, 0, 1, batch).WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectQuery("SELECT .* FROM .project. WHERE id IN ").WithArgs(7).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	m.ExpectExec("UPDATE .storage_file_ref. SET .* WHERE owner_type = .*owner_id = ").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectExec("INSERT INTO .storage_change.").WillReturnResult(sqlmock.NewResult(6, 1))
	m.ExpectCommit()
	if err := ConfirmProjectPurge(ctx, 1, 0, 7, plan.Revision, false); err != nil {
		t.Fatalf("confirm: %v", err)
	}
}

func TestManualPlanChangesWithScriptsAndPolicy(t *testing.T) {
	db, m := trackingDB(t)
	p := Project{Id: 7, UserId: 1}
	plan := manualProjectPurge{preview: true, policy: DefaultRetentionPolicy()}
	links := projectLinks{screenplays: map[int][]int{7: {31, 32}}}
	check := func(mustLock bool) error {
		for _, table := range []string{"project_comment", "series_bible"} {
			suffix := ""
			if mustLock {
				suffix = "FOR UPDATE"
			}
			m.ExpectQuery("SELECT .* FROM ." + table + ". .*project_id IN .*" + suffix).WithArgs(7).WillReturnRows(sqlmock.NewRows([]string{"id", "user_id"}))
		}
		return plan.prepare(db, 1, p, nil, nil, links)
	}
	if err := check(false); err != nil || plan.plan.Screenplays != 2 || len(plan.plan.Revision) != 64 {
		t.Fatalf("preview %v %+v", err, plan.plan)
	}
	plan.preview, plan.revision = false, plan.plan.Revision
	if err := check(true); err != nil {
		t.Fatalf("unchanged: %v", err)
	}
	links.screenplays[7][0] = 33
	if err := check(true); err != ErrProjectPurgeChanged {
		t.Fatalf("different scripts: %v", err)
	}
	links.screenplays[7][0] = 31
	plan.policy.Revision++
	if err := check(true); err != ErrProjectPurgeChanged {
		t.Fatalf("different policy: %v", err)
	}
}

func TestProjectPurgeRechecksHiddenBindings(t *testing.T) {
	db, m := trackingDB(t)
	p := Project{Id: 5, UserId: 1}
	a := Asset{Id: 3, FileId: 55, CoverFileId: 16, LibraryCategory: "prop"}
	plan := manualProjectPurge{preview: true, policy: DefaultRetentionPolicy()}
	check := func() error {
		for _, table := range []string{"project_comment", "series_bible"} {
			m.ExpectQuery("SELECT .* FROM ." + table + ". .*project_id IN ").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id"}))
		}
		return plan.prepare(db, 1, p, nil, []Asset{a}, projectLinks{})
	}
	if err := check(); err != nil {
		t.Fatal(err)
	}
	plan.preview, plan.revision = false, plan.plan.Revision
	a.CoverFileId++
	if err := check(); err != ErrProjectPurgeChanged {
		t.Fatalf("changed binding: %v", err)
	}
}
