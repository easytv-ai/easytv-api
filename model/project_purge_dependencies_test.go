package model

import (
	"errors"
	"reflect"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/gorm"
)

func projectWorkRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"id", "user_id", "project_id", "canvas_id", "source_canvas_id", "status", "snapshot_id", "show_process", "open_source"})
}

func projectScriptRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"id", "user_id", "project_id", "canvas_id", "status"})
}

func TestProjectLinksOnlyReleaseLockedOwnedRecords(t *testing.T) {
	db, m := trackingDB(t)
	p := Project{Id: 7, UserId: 1}
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .work. WHERE .*project_id=.*canvas_id IN .*source_canvas_id IN .*FOR UPDATE").
		WithArgs(7, 13, 13).WillReturnRows(projectWorkRows().
		AddRow(70, 1, 7, 0, 0, WorkStatusPublished, 0, false, 0).
		AddRow(71, 1, 7, 13, 13, WorkStatusPublished, 99, true, 1))
	m.ExpectQuery("SELECT .* FROM .screenplay. WHERE .*project_id=.*canvas_id IN .*FOR UPDATE").
		WithArgs(7, 13).WillReturnRows(projectScriptRows().
		AddRow(31, 1, 7, 0, ScreenplayStatusFailed).
		AddRow(32, 1, 7, 0, ScreenplayStatusReady).
		AddRow(33, 1, 7, 13, ScreenplayStatusBuilt))
	for _, id := range []int{70, 71} {
		m.ExpectExec("UPDATE .work. SET .project_id.=. WHERE .*id=.*user_id=.*").
			WithArgs(0, id, 1).WillReturnResult(sqlmock.NewResult(0, 1))
	}
	m.ExpectExec("DELETE FROM .screenplay. WHERE .*project_id=.*user_id=.*id IN .*status IN ").
		WithArgs(7, 1, 31, 32, 33, -1, 1, 2).WillReturnResult(sqlmock.NewResult(0, 3))
	m.ExpectCommit()
	if err := db.Transaction(func(tx *gorm.DB) error {
		links, err := inspectProjectLinks(tx, []Project{p}, map[int][]int{7: {13}}, true)
		if err != nil {
			return err
		}
		return links.release(tx, p)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestProjectLinksChangedScriptRollsBackWork(t *testing.T) {
	db, m := trackingDB(t)
	p := Project{Id: 7, UserId: 1}
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .work. .*FOR UPDATE").
		WillReturnRows(projectWorkRows().AddRow(70, 1, 7, 0, 0, WorkStatusPublished, 0, false, 0))
	m.ExpectQuery("SELECT .* FROM .screenplay. .*FOR UPDATE").
		WillReturnRows(projectScriptRows().AddRow(31, 1, 7, 0, ScreenplayStatusReady))
	m.ExpectExec("UPDATE .work. SET .project_id.=. WHERE .*id=.*user_id=.*").
		WithArgs(0, 70, 1).WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectExec("DELETE FROM .screenplay. WHERE .*project_id=.*user_id=.*id IN .*status IN ").
		WithArgs(7, 1, 31, -1, 1, 2).WillReturnResult(sqlmock.NewResult(0, 0))
	m.ExpectRollback()
	err := db.Transaction(func(tx *gorm.DB) error {
		links, err := inspectProjectLinks(tx, []Project{p}, nil, true)
		if err != nil {
			return err
		}
		return links.release(tx, p)
	})
	if !errors.Is(err, ErrProjectPurgeBlocked) {
		t.Fatalf("unexpected error after a concurrent change: %v", err)
	}
}

func TestProjectLinksBatchProtectsBothEnds(t *testing.T) {
	db, m := trackingDB(t)
	projects := []Project{{Id: 7, UserId: 1}, {Id: 8, UserId: 1}, {Id: 9, UserId: 2}}
	canvases := map[int][]int{7: {13}, 8: {14}, 9: {15}}
	for _, tc := range []struct {
		name         string
		work, script *sqlmock.Rows
		blocked      map[int]bool
	}{
		{"cross project", projectWorkRows(), projectScriptRows().AddRow(1, 1, 7, 14, ScreenplayStatusBuilt), map[int]bool{7: true, 8: true}},
		{"external project", projectWorkRows(), projectScriptRows().AddRow(1, 1, 20, 14, ScreenplayStatusBuilt), map[int]bool{8: true}},
		{"external canvas", projectWorkRows(), projectScriptRows().AddRow(1, 1, 7, 44, ScreenplayStatusBuilt), map[int]bool{7: true}},
		{"foreign owner", projectWorkRows(), projectScriptRows().AddRow(1, 3, 7, 13, ScreenplayStatusReady), map[int]bool{7: true}},
		{"active", projectWorkRows(), projectScriptRows().AddRow(1, 2, 9, 0, ScreenplayStatusGenerating), map[int]bool{9: true}},
		{"unknown", projectWorkRows(), projectScriptRows().AddRow(1, 2, 9, 0, 100), map[int]bool{9: true}},
		{"live process", projectWorkRows().AddRow(1, 1, 7, 13, 0, WorkStatusPublished, 0, true, 0), projectScriptRows(), map[int]bool{7: true}},
		{"live clone", projectWorkRows().AddRow(1, 1, 7, 0, 13, WorkStatusPublished, 0, false, 1), projectScriptRows(), map[int]bool{7: true}},
		{"foreign work", projectWorkRows().AddRow(1, 1, 9, 0, 0, WorkStatusDraft, 0, false, 0), projectScriptRows(), map[int]bool{9: true}},
		{"completed", projectWorkRows().AddRow(1, 2, 9, 15, 15, WorkStatusPublished, 7, true, 1), projectScriptRows().AddRow(1, 1, 7, 13, ScreenplayStatusBuilt), map[int]bool{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m.ExpectQuery("SELECT .* FROM .work. WHERE .*project_id IN .*ORDER BY id$").WillReturnRows(tc.work)
			m.ExpectQuery("SELECT .* FROM .screenplay. WHERE .*project_id IN .*ORDER BY id$").WillReturnRows(tc.script)
			links, err := inspectProjectLinks(db, projects, canvases, false)
			if err != nil || !reflect.DeepEqual(links.blocked, tc.blocked) {
				t.Fatalf("blocked projects %v, want %v, err=%v", links.blocked, tc.blocked, err)
			}
			if err := links.release(db, projects[0]); !errors.Is(err, ErrProjectPurgeBlocked) {
				t.Fatalf("read-only inspection allowed release: %v", err)
			}
		})
	}
}

func TestProjectWorkUnlinkPreservesIndependentFields(t *testing.T) {
	parent := map[int]int{13: 7, 14: 8}
	for _, tc := range []struct {
		name   string
		w      Work
		fields map[string]any
	}{
		{"draft", Work{ProjectId: 7, CanvasId: 13, SourceCanvasId: 13, Status: WorkStatusDraft, ShowProcess: true, OpenSource: 1},
			map[string]any{"project_id": 0, "canvas_id": 0, "source_canvas_id": 0, "show_process": false, "open_source": 0}},
		{"video only", Work{ProjectId: 7, CanvasId: 13, Status: WorkStatusPublished, SnapshotId: 5}, map[string]any{"project_id": 0, "canvas_id": 0}},
		{"other project", Work{ProjectId: 8, CanvasId: 14, SourceCanvasId: 13, Status: WorkStatusPublished, ShowProcess: true}, map[string]any{"source_canvas_id": 0}},
		{"independent snapshot", Work{ProjectId: 8, CanvasId: 13, Status: WorkStatusPublished, SnapshotId: 5, ShowProcess: true}, map[string]any{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fields, safe := unlinkWorkFields(tc.w, 7, parent)
			if !safe || !reflect.DeepEqual(fields, tc.fields) {
				t.Fatalf("unexpected updates %v (safe=%t)", fields, safe)
			}
		})
	}
}
