package model

import (
	"errors"
	"gorm.io/gorm"
	"testing"
	"time"
)

func TestAssetLabLegacyRecovery(t *testing.T) {
	db := labDB(t)
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	DB = tx
	defer func() { tx.Rollback(); DB = db }()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	uid := int(time.Now().UnixNano() / 1000)
	p := Project{UserId: uid, Name: "legacy"}
	must(tx.Create(&p).Error)
	var ids []int
	for i := 0; i < 2; i++ {
		c := Canvas{UserId: uid, ProjectId: p.Id, Graph: EmptyCanvasGraph, ShareEnabled: true, ShareToken: NewTaskNo()}
		must(tx.Create(&c).Error)
		must(tx.Delete(&c).Error)
		ids = append(ids, c.Id)
	}
	must(tx.Delete(&p).Error)
	r, err := RestoreProjectInSpace(uid, 0, uid, p.Id)
	must(err)
	var active []Canvas
	must(tx.Where("project_id=?", p.Id).Find(&active).Error)
	if r.Restored != 2 || len(active) != len(ids) {
		t.Fatal("legacy project did not recover all canvases")
	}
	for _, cv := range active {
		if cv.ShareToken != "" || cv.ShareEnabled || cv.TrashBatch != "" {
			t.Fatal("legacy share reopened")
		}
	}
}

func TestAssetLabTeamCopyPolicy(t *testing.T) {
	db := labDB(t)
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	DB = tx
	defer func() { tx.Rollback(); DB = db }()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	uid := int(time.Now().UnixNano() / 1000)
	team := Team{OwnerId: uid + 1, Name: "export"}
	must(tx.Create(&team).Error)
	m := TeamMember{TeamId: team.Id, UserId: uid, Role: TeamRoleMember}
	must(tx.Create(&m).Error)
	check := func(expected int) {
		t.Helper()
		got, err := LockAssetImportScope(tx, uid, 0)
		must(err)
		if got != expected {
			t.Fatalf("copy source = %d want %d", got, expected)
		}
	}
	check(team.Id)
	must(SetAssetCopyPolicy(uid+1, team.Id, 0, "internal", nil))
	check(0)
	if !errors.Is(SetAssetCopyPolicy(uid, team.Id, 1, "allow", nil), ErrNotFound) {
		t.Fatal("non-owner policy")
	}
	must(SetAssetCopyPolicy(uid+1, team.Id, 1, "approved", []int{m.Id}))
	check(team.Id)
	if !errors.Is(SetAssetCopyPolicy(uid+1, team.Id, 1, "allow", nil), ErrNotFound) {
		t.Fatal("stale policy")
	}
	must(SetAssetCopyPolicy(uid+1, team.Id, 2, "approved", nil))
	check(0)
}

func TestAssetLabFreezeLegacyProcess(t *testing.T) {
	db := labDB(t)
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	DB = tx
	defer func() { tx.Rollback(); DB = db }()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	uid := int(time.Now().UnixNano() / 1000)
	p := Project{UserId: uid, Name: "freeze"}
	must(tx.Create(&p).Error)
	c := Canvas{UserId: uid, ProjectId: p.Id, Name: "public", Graph: EmptyCanvasGraph}
	must(tx.Create(&c).Error)
	w := Work{UserId: uid, CanvasId: c.Id, SourceCanvasId: c.Id, ShowProcess: true, OpenSource: 1, Status: WorkStatusPublished}
	must(tx.Session(&gorm.Session{SkipHooks: true}).Create(&w).Error)
	_, _, err := SaveCanvas(uid, c.Id, c.Version, map[string]any{"name": "private", "graph": `{"nodes":[{"id":"secret"}],"edges":[]}`})
	must(err)
	must(tx.First(&w, w.Id).Error)
	snap, err := WorkSnapshot(tx, &w)
	must(err)
	if snap == nil || snap.Data == "" || w.SnapshotId == 0 {
		t.Fatal("missing legacy snapshot")
	}
	source, err := w.CloneSource()
	must(err)
	if source.Graph != SanitizeSharedGraph(EmptyCanvasGraph) {
		t.Fatal("legacy publication followed a private edit")
	}
}
