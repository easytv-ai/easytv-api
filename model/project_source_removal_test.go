package model

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/gorm"
)

func TestProjectRemovalScope(t *testing.T) {
	p := Project{Id: 7, UserId: 1, TeamId: 11}
	old := Asset{Id: 5, UserId: 1, ProjectId: 7, TeamId: 11, Source: AssetSourceGenerated, FileId: 8}
	for _, version := range []int{0, legacyAssetWaiting, 1} {
		a := old
		a.RetentionPolicy = version
		if version > 0 {
			a.OriginProjectId = p.Id
		}
		if !removableProjectSource(a, 1, p) || removableProjectSource(a, 2, p) {
			t.Fatalf("invalid owner check for version %d", version)
		}
	}
	db, _ := trackingDB(t)
	for _, change := range []func(*Asset){
		func(a *Asset) { a.UserId++ },
		func(a *Asset) { a.TeamId++ },
		func(a *Asset) { a.ProjectId++ },
		func(a *Asset) { a.OriginProjectId = 8 },
		func(a *Asset) { a.RetentionPolicy = 1 }, // 新版缺少明确来源
		func(a *Asset) { a.RetentionPolicy = -2 },
		func(a *Asset) { a.SourceExpiresAt = 23 },
		func(a *Asset) { a.Purpose = AssetPurposeProject },
		func(a *Asset) { a.LibraryCategory = "scene" },
		func(a *Asset) { a.Source = AssetSourceMedia },
		func(a *Asset) { a.SourceRemovedAt = 2 },
		func(a *Asset) { a.DeletedAt.Valid = true },
		func(a *Asset) { a.FileId = 0 },
	} {
		a := old
		change(&a)
		if ids, err := unusedProjectSources(db, 1, p, []Asset{a}, nil, true); err != nil || len(ids) > 0 {
			t.Fatalf("ineligible source reached dependency checks: %v %v", ids, err)
		}
	}
}

func TestProjectRemovalReferenceChecks(t *testing.T) {
	db, m := trackingDB(t)
	p := Project{Id: 7, UserId: 1}
	owners := projectOwners{"project": {7: true}, "canvas": {11: true}, "canvas_version": {13: true, 12: true}, "canvas_timeline": {14: true}}
	for _, lock := range []bool{false, true} {
		files := sqlmock.NewRows([]string{"id", "provider", "instance", "storage_key", "object_identity", "url_hash", "size", "state", "checksum"})
		refs := sqlmock.NewRows([]string{"owner_type", "owner_id", "file_id", "slot", "url_hash", "active"})
		var assets []Asset
		for _, id := range []int{4, 1, 2, 3, 5, 6, 7, 8, 9, 10} {
			key := fmt.Sprintf("test_file_%d", id)
			a := Asset{Id: id, UserId: 1, ProjectId: p.Id, FileId: 100 + id, StorageKey: key, Url: "/upload/" + key, Size: 55, Source: AssetSourceGenerated}
			if id == 9 {
				a.RetentionPolicy, a.OriginProjectId, a.SourceExpiresAt = 2, p.Id, 45
			}
			if id == 10 {
				a.RetentionPolicy = legacyAssetWaiting
			}
			assets = append(assets, a)
			f := NewStorageFile("local", "lab", "", key)
			files.AddRow(a.FileId, f.Provider, f.Instance, f.StorageKey, f.ObjectIdentity, digest(a.Url), a.Size, FileReady, digest(key))
			if id != 8 { // 缺少绑定，不能仅凭 URL 确认
				refs.AddRow("asset", id, a.FileId, "original", digest(a.Url), true)
			}
		}
		query := "SELECT .* FROM .storage_file. .*ORDER BY id"
		if lock {
			query += " FOR UPDATE"
		}
		m.ExpectQuery(query + "$").WillReturnRows(files)
		m.ExpectQuery("SELECT .* FROM .storage_file_ref. .*owner_type='asset'").WillReturnRows(refs)
		m.ExpectQuery("SELECT asset.id AS target,r.* FROM .asset. JOIN storage_file_ref r").
			WillReturnRows(sqlmock.NewRows([]string{"target", "owner_type", "owner_id"}).
				AddRow(1, "canvas", 11).AddRow(2, "canvas", 50).AddRow(3, "work", 11).AddRow(4, "canvas_version", 13))
		for _, table := range []string{"work", "skill", "subject", "subject_version", "canvas", "canvas_version", "canvas_workflow", "canvas_timeline", "generation_task", "generation_batch_item", "compose_job", "media_job"} {
			sql := "SELECT .* FROM ." + table + ". WHERE "
			if owners[table] != nil {
				sql += "id NOT IN "
			}
			rows := sqlmock.NewRows([]string{"graph"})
			if table == "canvas_version" {
				rows.AddRow(`{"assetId":5}`)
			}
			m.ExpectQuery(sql).WillReturnRows(rows)
		}
		// 只排除本项目和本批画布及其版本。6 为外部 URL 引用，7 的权限未通过。
		checks := sqlmock.NewRows([]string{"id", "verified", "pinned"})
		for _, a := range assets {
			checks.AddRow(a.Id, a.Id != 7, a.Id == 6)
		}
		m.ExpectQuery("SELECT id, .*p.id NOT IN .*c.id NOT IN .*v.id NOT IN .*l.id NOT IN .*canvas_workflow .* FROM .asset.").
			WithArgs(4, 1, 6, 7, 9, 10, 7, 11, 12, 13, 14, 4, 1, 2, 3, 5, 6, 7, 8, 9, 10).WillReturnRows(checks)
		ids, err := unusedProjectSources(db, 1, p, assets, owners, lock)
		if err != nil || !slices.Equal(ids, []int{1, 4, 9, 10}) {
			t.Fatalf("lock=%t eligible=%v err=%v", lock, ids, err)
		}
	}
}

func TestProjectRemovalOnlyMarksSources(t *testing.T) {
	db, m := trackingDB(t)
	p := Project{Id: 7, UserId: 1}
	policy := DefaultRetentionPolicy()
	policy.Revision = 3
	if err := removeProjectSources(db, 2, p, []int{5}, policy); !errors.Is(err, ErrProjectPurgeBlocked) {
		t.Fatal("allowed a different user to remove sources")
	}
	for _, changed := range []int64{1, 0} {
		m.ExpectBegin()
		m.ExpectExec("UPDATE .asset. SET .recycle_after.=GREATEST.*retention_policy.=CASE WHEN retention_policy>0 THEN retention_policy ELSE .*source_remove_reason.*source_removed_at.*WHERE .*project_id=.*user_id=.*team_id=.*library_category.*origin_project_id").
			WithArgs(sqlmock.AnyArg(), 4, "project", sqlmock.AnyArg(), 5, 7, 1, 0, "generated", "compose", "upload", "import", 7, -1, 7).
			WillReturnResult(sqlmock.NewResult(0, changed))
		if changed == 0 {
			m.ExpectRollback()
		} else {
			m.ExpectCommit()
		}
		err := db.Transaction(func(tx *gorm.DB) error { return removeProjectSources(tx, 1, p, []int{5}, policy) })
		if changed == 1 && err != nil || changed == 0 && !errors.Is(err, ErrProjectPurgeChanged) {
			t.Fatalf("changed=%d err=%v", changed, err)
		}
	}
}

func TestAssetLabProjectSourceRemoval(t *testing.T) {
	tx := labDB(t).Begin()
	defer tx.Rollback()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(tx.Error)
	user := User{Username: NewTaskNo()}
	must(tx.Create(&user).Error)
	p := Project{UserId: user.Id, Name: "source removal"}
	must(tx.Create(&p).Error)
	add := func() Asset {
		key := "project-" + NewTaskNo()
		a := Asset{ProjectId: p.Id, UserId: user.Id, Type: AssetTypeImage, Source: AssetSourceGenerated, Size: 22, Url: "/upload/" + key, StorageKey: key}
		f, err := BeginStorageFile(tx, "local", "lab", "", key)
		must(err)
		must(FinishStorageFile(tx, f.Id, a.Url, digest(key), a.Size, true))
		must(tx.Create(&a).Error)
		must(tx.First(&a, a.Id).Error)
		return a
	}
	onlyHere, byID, byURL := add(), add(), add()
	graph := func(a Asset) string {
		return fmt.Sprintf(`{"nodes":[{"assetId":%d,"src":%q}]}`, a.Id, a.Url)
	}
	cv := Canvas{UserId: user.Id, ProjectId: p.Id, Graph: graph(onlyHere)}
	must(tx.Create(&cv).Error)
	other := Canvas{UserId: user.Id, Graph: "{}"}
	must(tx.Create(&other).Error)
	// 旧版本未经过引用跟踪，仍需区分即将删除和独立存留的版本。
	legacy := tx.Session(&gorm.Session{SkipHooks: true})
	v := CanvasVersion{CanvasId: cv.Id, UserId: user.Id, Graph: graph(onlyHere)}
	must(legacy.Create(&v).Error)
	must(legacy.Create(&CanvasVersion{CanvasId: other.Id, UserId: user.Id, Graph: fmt.Sprintf(`{"assetId":%d}`, byID.Id)}).Error)
	must(legacy.Create(&CanvasVersion{CanvasId: other.Id, UserId: user.Id, Graph: fmt.Sprintf(`{"src":%q}`, byURL.Url)}).Error)
	owners := projectOwners{"project": {p.Id: true}, "canvas": {cv.Id: true}, "canvas_version": {v.Id: true}}
	for _, lock := range []bool{false, true} {
		ids, err := unusedProjectSources(tx, user.Id, p, []Asset{onlyHere, byID, byURL}, owners, lock)
		must(err)
		if !slices.Equal(ids, []int{onlyHere.Id}) {
			t.Fatalf("lock=%t got %v, want only %d", lock, ids, onlyHere.Id)
		}
		if lock {
			must(removeProjectSources(tx, user.Id, p, ids, DefaultRetentionPolicy()))
		}
	}
	var row Asset
	must(tx.First(&row, onlyHere.Id).Error)
	if row.SourceRemovedAt <= 0 || row.SourceRemoveReason != "project" || row.RecycleAfter < row.SourceRemovedAt+30*daySeconds || row.RetentionPolicy <= 0 || row.FileId != onlyHere.FileId {
		t.Fatal("missing source marker, version, file binding or grace period")
	}
}
