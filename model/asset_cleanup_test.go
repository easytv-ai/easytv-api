package model

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestAssetCleanupFilters(t *testing.T) {
	for _, f := range []AssetCleanupFilters{nil, {""}, {"other"}, {"unused", "unused"}, {"unassigned", "archived", "unused", "unused"}} {
		if f.Valid() {
			t.Fatalf("accepted invalid filters: %v", f)
		}
	}
	filters := AssetCleanupFilters{"unassigned", "archived", "unused"}
	archived := Asset{OriginProjectId: 4, CreatedAt: 10, LastUnreferencedAt: 25}
	if !filters.Valid() || !slices.Equal(filters.matches(archived, lifecycleFlags{Released: 30}, 30), filters) {
		t.Fatal("archived source should match all three filters")
	}
	unused := AssetCleanupFilters{"unused"}
	project := AssetCleanupFilters{"unused_project"}
	if filters.matches(archived, lifecycleFlags{ProjectRetained: true}, 30) != nil ||
		!slices.Equal(project.matches(archived, lifecycleFlags{ProjectRetained: true}, 30), project) ||
		project.matches(archived, lifecycleFlags{}, 30) != nil ||
		unused.matches(Asset{ProjectId: 9, CreatedAt: 1}, lifecycleFlags{}, 30) != nil {
		t.Fatal("active and unknown projects must never leak into default cleanup")
	}
	if unused.matches(archived, lifecycleFlags{Released: 31}, 30) != nil || unused.matches(archived, lifecycleFlags{Released: 20}, 24) != nil ||
		unused.matches(Asset{}, lifecycleFlags{}, 30) != nil || unused.matches(Asset{CreatedAt: 40}, lifecycleFlags{}, 30) != nil {
		t.Fatal("recent activity or missing creation date treated as long unused")
	}
	if (AssetCleanupFilters{"archived"}).matches(Asset{ProjectId: 9, OriginProjectId: 9}, lifecycleFlags{}, 30) != nil ||
		(AssetCleanupFilters{"archived"}).matches(Asset{}, lifecycleFlags{}, 30) != nil {
		t.Fatal("active or never assigned asset classified as archived")
	}
}

func cleanupDB(t *testing.T) sqlmock.Sqlmock {
	t.Helper()
	db, m := trackingDB(t)
	old := DB
	DB = db
	t.Cleanup(func() { DB = old })
	return m
}

func TestAssetCleanupInvalidRequestOrViewer(t *testing.T) {
	m := cleanupDB(t)
	ctx := context.Background()
	f := AssetCleanupFilters{"unused"}
	for _, ids := range [][]int{nil, {0}, {-1}, {1, 1}, make([]int, AssetRemovalLimit+1)} {
		if _, err := ConfirmAssetCleanup(ctx, 1, 0, f, ids); !errors.Is(err, ErrNotFound) {
			t.Fatalf("accepted invalid ids: %v", ids)
		}
	}
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .team_member. .*FOR UPDATE").WithArgs(7, 1).
		WillReturnRows(sqlmock.NewRows([]string{"role", "permission"}).AddRow(TeamRoleMember, TeamPermViewer))
	m.ExpectRollback()
	if _, err := ConfirmAssetCleanup(ctx, 1, 7, f, []int{9}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("viewer access: %v", err)
	}
}

const cleanupCandidateSQL = "SELECT .* FROM .asset. WHERE .*user_id=.*team_id=.*source IN .*source_removed_at IS NULL.*library_category.*purpose.*NOT EXISTS.*p.deleted_at IS NOT NULL"

func TestAssetCleanupPreviewAdvancesPastProtectedPage(t *testing.T) {
	m := cleanupDB(t)
	m.ExpectBegin()
	rows := sqlmock.NewRows([]string{"id", "file_id"})
	flags := sqlmock.NewRows([]string{"id", "used"})
	for id := 101; id > 0; id-- {
		rows.AddRow(id, id)
		flags.AddRow(id, true)
	}
	m.ExpectQuery(cleanupCandidateSQL+".*origin_project_id>0.*id<.*ORDER BY id DESC LIMIT 101$").
		WithArgs(1, 0, "generated", "compose", "upload", "import", -1, 102).WillReturnRows(rows)
	m.ExpectQuery("SELECT .* FROM .storage_file. .*ORDER BY id$").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	m.ExpectQuery("SELECT .* FROM .storage_file_ref.").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	m.ExpectQuery("SELECT id,.* AS used FROM .asset.").WillReturnRows(flags)
	m.ExpectQuery("SELECT .* FROM .work.").WillReturnRows(sqlmock.NewRows([]string{"asset_id"}))
	m.ExpectQuery("SELECT id, .*p.deleted_at IS NOT NULL.* AS pinned .*").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	m.ExpectCommit()
	page, err := PreviewAssetCleanup(context.Background(), 1, 0, AssetCleanupFilters{"archived"}, 102)
	if err != nil || page.Items == nil || len(page.Items) != 0 || page.NextBeforeID != 2 {
		t.Fatalf("preview: %+v %v", page, err)
	}
}

func TestAssetCleanupRechecksAndOnlyRemovesSources(t *testing.T) {
	m := cleanupDB(t)
	// 8 通过，9 近期解绑，10 回收站，11 找不到授权，12 缺少绑定，13 不在本人空间。
	for _, affected := range []int64{1, 0} {
		m.ExpectBegin()
		m.ExpectQuery("SELECT .* FROM .asset_retention_policy. .*FOR SHARE").WillReturnRows(sqlmock.NewRows([]string{"revision"}))
		rows := sqlmock.NewRows([]string{"id", "user_id", "project_id", "file_id", "storage_key", "url", "size", "source", "created_at", "retention_policy"})
		files := sqlmock.NewRows([]string{"id", "provider", "instance", "storage_key", "object_identity", "url_hash", "size", "state", "checksum"})
		refs := sqlmock.NewRows([]string{"owner_type", "owner_id", "file_id", "slot", "url_hash", "active"})
		flags := sqlmock.NewRows([]string{"id", "used"})
		checks := sqlmock.NewRows([]string{"id", "verified", "pinned"})
		f := NewStorageFile("local", "lab", "", "clip")
		for id := 8; id <= 12; id++ {
			rows.AddRow(id, 1, 0, id, "clip", "/clip", 55, AssetSourceUpload, 1, 2)
			files.AddRow(id, f.Provider, f.Instance, f.StorageKey, f.ObjectIdentity, digest("/clip"), 55, FileReady, digest("clip"))
			if id != 12 {
				refs.AddRow("asset", id, id, "original", digest("/clip"), true)
			}
			flags.AddRow(id, false)
			checks.AddRow(id, id != 11, id == 10)
		}
		m.ExpectQuery(cleanupCandidateSQL + ".*created_at.*last_unreferenced_at.*id IN .*ORDER BY id FOR UPDATE").WillReturnRows(rows)
		m.ExpectQuery("SELECT .* FROM .storage_file. .*ORDER BY id FOR UPDATE").WillReturnRows(files)
		m.ExpectQuery("SELECT .* FROM .storage_file_ref.").WillReturnRows(refs)
		m.ExpectQuery("SELECT id,.* AS used FROM .asset.").WillReturnRows(flags)
		for _, table := range []string{"work", "skill", "subject", "subject_version", "canvas", "canvas_version", "canvas_workflow", "canvas_timeline", "generation_task", "generation_batch_item", "compose_job", "media_job"} {
			m.ExpectQuery("SELECT .* FROM ." + table + ". WHERE ").WillReturnRows(sqlmock.NewRows([]string{"id"}))
		}
		m.ExpectQuery("SELECT id, .*asset_grant.*p.deleted_at IS NOT NULL.*canvas_workflow .* AS pinned FROM .asset. .*library_category.*").
			WithArgs(8, 9, 10, 11, 8, 9, 10, 11, 12).WillReturnRows(checks)
		m.ExpectQuery("SELECT id,.* AS released FROM .asset. .*").WithArgs(8, 9).
			WillReturnRows(sqlmock.NewRows([]string{"id", "used", "released"}).AddRow(8, false, 0).AddRow(9, false, time.Now().Unix()))
		m.ExpectExec("UPDATE .asset. SET .recycle_after.=GREATEST.*retention_policy.=CASE .*source_remove_reason.*source_removed_at.*WHERE .*user_id=.*team_id=.*source_removed_at IS NULL.*library_category.*p.deleted_at IS NOT NULL.*id IN .*NOT EXISTS.*storage_file_ref").
			WithArgs(sqlmock.AnyArg(), 1, "manual", sqlmock.AnyArg(), 1, 0, "generated", "compose", "upload", "import", -1, sqlmock.AnyArg(), sqlmock.AnyArg(), 8).
			WillReturnResult(sqlmock.NewResult(0, affected))
		if affected == 0 {
			m.ExpectRollback()
		} else {
			m.ExpectCommit()
		}
		result, err := ConfirmAssetCleanup(context.Background(), 1, 0, AssetCleanupFilters{"unused"}, []int{8, 9, 10, 11, 12, 13})
		if affected == 0 {
			if result != nil || !errors.Is(err, ErrAssetCheckIncomplete) {
				t.Fatalf("did not roll back: %+v, %v", result, err)
			}
		} else if err != nil || !slices.Equal(result.Removed, []int{8}) || !slices.Equal(result.Missing, []int{9, 10, 11, 12, 13}) {
			t.Fatalf("unexpected result: %+v, %v", result, err)
		}
	}
}
