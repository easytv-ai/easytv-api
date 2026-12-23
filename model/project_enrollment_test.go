package model

import (
	"context"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/gorm"
)

func TestEarlyTrashRequiresConsistentOwnership(t *testing.T) {
	deleted := gorm.DeletedAt{Time: time.Now().Add(-90 * 24 * time.Hour), Valid: true}
	project := Project{Id: 17, UserId: 1, DeletedAt: deleted}
	cv := Canvas{Id: 19, ProjectId: 17, UserId: 1, DeletedAt: deleted}
	if !projectCanvasMatches(project, cv) {
		t.Fatal("legacy deleted canvas failed verification")
	}
	for _, change := range []func(*Canvas){
		func(c *Canvas) { c.DeletedAt.Valid = false },
		func(c *Canvas) { c.ProjectId++ },
		func(c *Canvas) { c.UserId++ },
		func(c *Canvas) { c.TrashBatch = strings.Repeat("Z", 32) },
	} {
		c := cv
		change(&c)
		if projectCanvasMatches(project, c) {
			t.Fatalf("accepted an unrelated canvas: %+v", c)
		}
	}
	project.TrashPolicy = unbatchedTrashPolicy
	project.TrashExpiresAt = time.Now().Unix() - 1
	r := projectPurgeRequest{policy: unbatchedTrashPolicy, expires: project.TrashExpiresAt, cutoff: time.Now().Unix() - 30*daySeconds}
	if !r.due(project) || !projectCanvasMatches(project, cv) {
		t.Fatal("verified early project never expires")
	}
	project.TrashPolicy = projectTrashPolicy
	if r.due(project) || projectCanvasMatches(project, cv) {
		t.Fatal("lost batch on modern project")
	}
}

func TestEarlierStandaloneCanvasFollowsProjectDeadline(t *testing.T) {
	now := time.Now()
	p := Project{Id: 7, UserId: 1, DeletedAt: gorm.DeletedAt{Time: now, Valid: true}}
	cv := Canvas{ProjectId: 7, UserId: 1, DeletedAt: gorm.DeletedAt{Time: now.Add(-time.Hour), Valid: true}}
	if !projectCanvasMatches(p, cv) {
		t.Fatal("early project")
	}
	p.TrashBatch = strings.Repeat("A", 32)
	p.TrashPolicy = projectTrashPolicy
	if !projectCanvasMatches(p, cv) {
		t.Fatal("standalone canvas")
	}
	cv.TrashBatch = strings.Repeat("B", 32)
	if !projectCanvasMatches(p, cv) {
		t.Fatal("prior batch")
	}
	cv.DeletedAt.Time = now.Add(time.Hour)
	if projectCanvasMatches(p, cv) {
		t.Fatal("newer deletion accepted")
	}
	cv.DeletedAt.Time = now.Add(-time.Hour)
	cv.TrashBatch = "corrupt"
	if projectCanvasMatches(p, cv) {
		t.Fatal("invalid batch accepted")
	}
}

func useEnrollmentDB(t *testing.T) sqlmock.Sqlmock {
	t.Helper()
	for _, key := range []string{"ASSET_AUTO_PURGE_DISABLED", "ASSET_PURGE_DISABLED", "WORKER_TAG"} {
		t.Setenv(key, "")
	}
	db, m := trackingDB(t)
	old := DB
	DB = db
	t.Cleanup(func() { DB = old })
	return m
}
func expectEnrollmentPolicy(m sqlmock.Sqlmock, enabled bool) {
	m.ExpectQuery("SELECT .* FROM .asset_retention_policy. .*").WillReturnRows(sqlmock.NewRows([]string{
		"revision", "enabled", "generated_days", "upload_days", "compose_days", "project_days", "media_days", "grace_days", "notice_days", "scan_minutes", "auto_after",
	}).AddRow(1, enabled, 30, 90, 90, 30, 7, 30, 7, 60, time.Now().Unix()+7*daySeconds))
}

func TestTrashEnrollmentDisabledOrPaused(t *testing.T) {
	m := useEnrollmentDB(t)
	for _, key := range []string{"ASSET_AUTO_PURGE_DISABLED", "ASSET_PURGE_DISABLED", "WORKER_TAG"} {
		t.Setenv(key, "true")
		_, err := EnrollLegacyTrash(context.Background(), 0)
		if !errors.Is(err, ErrPurgePaused) {
			t.Fatalf("ignored %s: %v", key, err)
		}
		t.Setenv(key, "")
	}
	m.ExpectBegin()
	expectEnrollmentPolicy(m, false)
	m.ExpectRollback()
	if _, err := EnrollLegacyTrash(context.Background(), 0); !errors.Is(err, ErrPurgePaused) {
		t.Fatalf("disabled: %v", err)
	}
	m.ExpectBegin()
	expectEnrollmentPolicy(m, true)
	m.ExpectRollback()
	if err := (&projectPurgeRequest{}).run(context.Background(), 1, 0, 17); !errors.Is(err, ErrPurgePaused) {
		t.Fatalf("notice period: %v", err)
	}
}

func TestTrashEnrollmentSkipsBlockedAndStartsFullPeriod(t *testing.T) {
	m := useEnrollmentDB(t)
	deleted := time.Now().Add(-365 * 24 * time.Hour)
	batch := strings.Repeat("A", 32)
	m.ExpectBegin()
	expectEnrollmentPolicy(m, true)
	m.ExpectQuery("SELECT .* FROM .project. .*trash_policy=0.*trash_expires_at.*ORDER BY id.*FOR UPDATE").WillReturnRows(
		sqlmock.NewRows([]string{"id", "user_id", "deleted_at", "trash_batch"}).
			AddRow(17, 1, deleted, nil).AddRow(38, 1, deleted, batch).AddRow(62, 1, deleted, batch).AddRow(93, 1, deleted, batch))
	m.ExpectQuery("SELECT .* FROM .user. .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(1))
	m.ExpectQuery("SELECT .* FROM .canvas. .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "project_id", "deleted_at", "trash_batch"}).
		AddRow(27, 1, 17, deleted, nil).AddRow(28, 1, 38, deleted, batch).AddRow(29, 1, 93, deleted, batch))
	m.ExpectQuery("SELECT .* FROM .work. .*FOR UPDATE").WillReturnRows(projectWorkRows().AddRow(1, 1, 62, 0, 0, WorkStatusPublished, 0, false, 0))
	m.ExpectQuery("SELECT .* FROM .screenplay. .*FOR UPDATE").WillReturnRows(projectScriptRows().
		AddRow(1, 1, 38, 28, ScreenplayStatusGenerating).AddRow(2, 1, 93, 29, ScreenplayStatusBuilt).
		AddRow(3, 1, 93, 0, ScreenplayStatusFailed).AddRow(4, 1, 93, 0, ScreenplayStatusReady))
	for _, table := range []string{"storage_reservation", "generation_task", "generation_batch", "media_job", "compose_job", "canvas_timeline", "asset", "project_comment", "series_bible", "canvas_chat", "shot_review", "canvas_version", "canvas_timeline"} {
		m.ExpectQuery("SELECT .* FROM ." + table + ". .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	}
	m.ExpectExec("UPDATE .project. SET .trash_expires_at.=.,.trash_policy.=CASE WHEN .*trash_policy=0.*id IN .*").
		WithArgs(futureProjectDeadline{}, unbatchedTrashPolicy, projectTrashPolicy, 17, 62, 93).WillReturnResult(sqlmock.NewResult(0, 3))
	m.ExpectCommit()
	if next, err := EnrollLegacyTrash(context.Background(), 0); err != nil || next != 0 {
		t.Fatalf("next=%d err=%v", next, err)
	}
}

type futureProjectDeadline struct{}

func (futureProjectDeadline) Match(v driver.Value) bool {
	deadline, ok := v.(int64)
	return ok && deadline >= time.Now().Unix()+30*daySeconds-10 && deadline <= time.Now().Unix()+30*daySeconds
}
