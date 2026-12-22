package model

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/gorm"
)

func TestLegacyProjectRejectsUnknownBatch(t *testing.T) {
	tx, _ := trackingDB(t)
	deleted := gorm.DeletedAt{Time: time.Now().Add(-365 * 24 * time.Hour), Valid: true}
	p := Project{Id: 7, UserId: 1, TrashBatch: strings.Repeat("A", 32), DeletedAt: deleted}
	var rows []Project
	for _, modify := range []func(*Project){
		func(p *Project) { p.TrashBatch = "partial" },
		func(p *Project) { p.TrashBatch = strings.Repeat("!", 32) },
		func(p *Project) { p.TrashPolicy = projectTrashPolicy },
		func(p *Project) { p.TrashPolicy = legacyProjectWaiting },
		func(p *Project) { p.TrashExpiresAt = 1 },
		func(p *Project) { p.DeletedAt.Valid = false },
		func(p *Project) { p.UserId = 0 },
	} {
		q := p
		modify(&q)
		rows = append(rows, q)
	}
	eligible, protected, unresolved, err := classifyLegacyProjects(tx, rows, false)
	if err != nil || len(eligible) != 0 || protected != 0 || unresolved != len(rows) {
		t.Fatalf("invalid batches: %v %d %d %v", eligible, protected, unresolved, err)
	}
}

func TestLegacyProjectStageConflict(t *testing.T) {
	db, m := trackingDB(t)
	m.ExpectBegin()
	m.ExpectExec("UPDATE .project. SET .trash_policy.=.*deleted_at IS NOT NULL AND trash_policy=0.*CHAR_LENGTH.*trash_expires_at").
		WithArgs(legacyProjectWaiting, 15, 16).WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectRollback()
	if err := db.Transaction(func(tx *gorm.DB) error { return stageLegacyProjects(tx, []int{15, 16}) }); !errors.Is(err, ErrRetentionConflict) {
		t.Fatalf("accepted stale project enrollment: %v", err)
	}
	p := DefaultRetentionPolicy()
	p.CreatedAt = time.Now().Unix()
	if err := activateLegacyProjects(db, p); !errors.Is(err, ErrRetentionInvalid) {
		t.Fatalf("activated while disabled: %v", err)
	}
}

func TestAssetLabLegacyProjectEnrollment(t *testing.T) {
	tx := labDB(t).Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	defer tx.Rollback()
	DB = tx
	old := currentRetention.Load()
	defer currentRetention.Store(old)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	user := User{Username: NewTaskNo()}
	must(tx.Create(&user).Error)
	makeProject := func() (int, int) {
		p := Project{UserId: user.Id, Name: "legacy"}
		must(tx.Create(&p).Error)
		cv := Canvas{ProjectId: p.Id, UserId: user.Id, Graph: "{}"}
		must(tx.Create(&cv).Error)
		must(TrashProject(user.Id, p.Id))
		must(tx.Unscoped().Model(&p).UpdateColumns(map[string]any{"trash_policy": 0, "trash_expires_at": 0, "deleted_at": time.Now().Add(-365 * 24 * time.Hour)}).Error)
		return p.Id, cv.Id
	}
	valid, _ := makeProject()
	restore, _ := makeProject()
	_, mismatch := makeProject()
	_, running := makeProject()
	must(tx.Unscoped().Model(&Canvas{}).Where("id=?", mismatch).UpdateColumn("trash_batch", "").Error)
	must(tx.Create(&GenerationTask{UserId: user.Id, CanvasId: running, TaskNo: NewTaskNo(), Status: TaskStatusRunning, Type: TaskTypeImage}).Error)
	var rows []Project
	must(legacyProjectRows(tx).Where("user_id=?", user.Id).Order("id").Find(&rows).Error)
	for _, lock := range []bool{false, true} {
		ids, protected, unresolved, err := classifyLegacyProjects(tx, rows, lock)
		must(err)
		if len(ids) != 2 || ids[0] != valid || ids[1] != restore || protected != 1 || unresolved != 1 {
			t.Fatalf("lock=%t ids=%v protected=%d unresolved=%d", lock, ids, protected, unresolved)
		}
		if lock {
			must(stageLegacyProjects(tx, ids))
		}
	}
	get := func(id int) Project {
		var p Project
		must(tx.Unscoped().First(&p, id).Error)
		return p
	}
	if p := get(valid); p.TrashPolicy != legacyProjectWaiting || p.TrashExpiresAt != 0 || !p.DeletedAt.Valid {
		t.Fatal("staging changed recovery deadline")
	}
	must(RestoreProject(user.Id, restore))
	policy := DefaultRetentionPolicy()
	policy.Enabled = true
	policy.ProjectDays = 45
	policy.CreatedAt = time.Now().Unix()
	must(activateLegacyProjects(tx, policy))
	deadline := policy.CreatedAt + 45*daySeconds
	policy.CreatedAt += daySeconds
	must(activateLegacyProjects(tx, policy))
	active := get(valid)
	if !active.DeletedAt.Valid || active.TrashPolicy != projectTrashPolicy || active.TrashExpiresAt != deadline {
		t.Fatalf("activation changed recovery deadline: %+v", active)
	}
	if p := get(restore); p.TrashPolicy != 0 || p.TrashExpiresAt != 0 || p.DeletedAt.Valid {
		t.Fatal("restored project was activated")
	}
	if (&projectPurgeRequest{batch: active.TrashBatch, cutoff: time.Now().Unix()}).due(active) {
		t.Fatal("used the old deletion date to purge a migrated project")
	}
}
