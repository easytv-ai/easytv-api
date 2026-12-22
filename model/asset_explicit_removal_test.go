package model

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestAssetRemovalConfirmationsAreSubsets(t *testing.T) {
	req := AssetRemovalRequest{Scope: AssetSourceUpload, IDs: []int{1, 2}}
	if !req.Valid() {
		t.Fatal("old client cannot remove a record")
	}
	req.PurgeFiles = true
	for _, tc := range []struct {
		ids   []int
		valid bool
	}{
		{nil, false}, {[]int{}, true}, {[]int{2}, true}, {[]int{1, 2}, true},
		{[]int{1, 1}, false}, {[]int{3}, false}, {[]int{0}, false},
	} {
		req.PurgeIDs = tc.ids
		if req.Valid() != tc.valid {
			t.Fatalf("wrong approval for %v", tc.ids)
		}
	}
	req.PurgeFiles = false
	req.PurgeIDs = []int{2}
	if req.Valid() {
		t.Fatal("file cleanup without confirmation")
	}
	var result = AssetRemoval{Removed: []int{1}, Missing: []int{2}}
	if err := result.queueFiles(nil, 1, 0, []int{2}, func(StorageFile) bool { return true }); !errors.Is(err, ErrAssetCheckIncomplete) {
		t.Fatalf("missing source allowed to queue: %v", err)
	}
}

func TestAssetRemovalKeepsOtherEntriesAndProtectedFiles(t *testing.T) {
	asset, _, _ := purgeFixture()
	for _, tc := range []struct {
		name, scope string
		change      func(*Asset)
	}{
		{"still in library", AssetSourceUpload, func(a *Asset) { a.LibraryCategory = "scene" }},
		{"history still visible", AssetLibrary, func(a *Asset) { a.LibraryCategory = "scene" }},
		{"no binding", AssetSourceUpload, func(a *Asset) { a.FileId = 0 }},
		{"not confirmed", AssetSourceUpload, func(a *Asset) { a.Id++ }},
		{"project copy", AssetLibrary, func(a *Asset) { a.Purpose = AssetPurposeProject }},
		{"auxiliary", AssetLibrary, func(a *Asset) { a.Purpose = AssetPurposeAuxiliary }},
		{"media", AssetLibrary, func(a *Asset) { a.Source = AssetSourceMedia }},
		{"expired", AssetLibrary, func(a *Asset) { a.SourceRemoveReason = "expired" }},
		{"import awaiting canvas", AssetLibrary, func(a *Asset) { a.Source = AssetSourceImport; a.RecycleAfter = 500 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := asset
			if tc.scope == AssetLibrary {
				a.LibraryCategory, a.SourceRemoveReason, a.SourceRemovedAt = "scene", "manual", 50
				if tc.name == "history still visible" {
					a.SourceRemovedAt, a.SourceRemoveReason = 0, ""
				}
			}
			tc.change(&a)
			req := AssetRemovalRequest{Scope: tc.scope, IDs: []int{asset.Id}, PurgeFiles: true, PurgeIDs: []int{asset.Id}}
			db, _ := trackingDB(t)
			if ids, err := req.fileCandidates(db, []Asset{a}, 100); err != nil || len(ids) != 0 {
				t.Fatalf("unexpected early cleanup %v: %v", ids, err)
			}
		})
	}
}

func TestAssetRemovalRechecksLastEntry(t *testing.T) {
	for _, scope := range []string{AssetSourceUpload, AssetLibrary} {
		t.Run(scope, func(t *testing.T) {
			m := cleanupDB(t)
			a, f, r := purgeFixture()
			req := AssetRemovalRequest{Scope: scope, IDs: []int{a.Id}, PurgeFiles: true, PurgeIDs: []int{a.Id}}
			last := "source_removed_at IS NULL.*library_category"
			if scope == AssetLibrary {
				req.PreviousCategory = "scene"
				a.LibraryCategory, a.SourceRemovedAt, a.SourceRemoveReason = "scene", 50, "manual"
				last = "source_removed_at>0.*source_remove_reason IN .*library_category<>''"
			}
			m.ExpectBegin()
			m.ExpectQuery("SELECT .* FROM .asset. WHERE .*user_id = .*team_id = .*id IN .*FOR UPDATE").
				WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "type", "file_id", "source", "url", "storage_key", "size", "library_category", "source_removed_at", "source_remove_reason"}).
					AddRow(a.Id, a.UserId, "image", a.FileId, a.Source, a.Url, a.StorageKey, a.Size, a.LibraryCategory, a.SourceRemovedAt, a.SourceRemoveReason))
			m.ExpectQuery("SELECT .* FROM .storage_file. .*FOR UPDATE").WillReturnRows(mediaFileRows(f, FileReady, 0))
			m.ExpectQuery("SELECT .* FROM .storage_file_ref. WHERE owner_type='asset'").WillReturnRows(
				sqlmock.NewRows([]string{"owner_type", "owner_id", "active", "slot", "url_hash", "file_id"}).AddRow(r.OwnerType, r.OwnerId, true, r.Slot, r.URLHash, r.FileId))
			m.ExpectQuery("SELECT id,.* AS used FROM .asset.").WillReturnRows(sqlmock.NewRows([]string{"id", "used"}).AddRow(a.Id, false))
			for _, table := range []string{"work", "skill", "subject", "subject_version", "canvas", "canvas_version", "canvas_workflow", "canvas_timeline", "generation_task", "generation_batch_item", "compose_job", "media_job"} {
				m.ExpectQuery("SELECT .* FROM ." + table + ". WHERE").WillReturnRows(sqlmock.NewRows([]string{"id"}))
			}
			m.ExpectQuery("SELECT id, .*asset_grant.*p.deleted_at IS NOT NULL.*canvas_workflow .* AS pinned FROM .asset. .*"+last).
				WithArgs(a.Id, a.Id).WillReturnRows(sqlmock.NewRows([]string{"id", "verified", "pinned"}).AddRow(a.Id, true, false))
			m.ExpectExec("UPDATE .asset. SET .*recycle_after.* WHERE .*user_id = .*team_id = .*id IN ").WillReturnResult(sqlmock.NewResult(0, 1))
			// The last locked check can still exclude a record. No physical request may leak out.
			m.ExpectQuery("SELECT .* FROM .asset. WHERE .*source_removed_at>0.*NOT EXISTS.*project.*FOR UPDATE").
				WithArgs(a.UserId, 0, a.Id, AssetSourceUpload, AssetSourceImport, AssetSourceGenerated, AssetSourceCompose).
				WillReturnRows(sqlmock.NewRows([]string{"id"}))
			m.ExpectCommit()
			got, err := req.Apply(context.Background(), a.UserId, 0, func(StorageFile) bool { return true })
			if err != nil || !slices.Equal(got.Removed, req.IDs) || len(got.PendingFileIDs) != 0 {
				t.Fatalf("unexpected result: %+v, %v", got, err)
			}
		})
	}
}

func TestAssetRemovalRejectsChangedCategory(t *testing.T) {
	m := cleanupDB(t)
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .asset. WHERE .*library_category <> ''.*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id", "library_category"}).AddRow(1, "prop"))
	m.ExpectRollback()
	req := AssetRemovalRequest{Scope: AssetLibrary, IDs: []int{1}, PurgeFiles: true, PurgeIDs: []int{1}, PreviousCategory: "scene"}
	if got, err := req.Apply(context.Background(), 1, 0, func(StorageFile) bool { return true }); !errors.Is(err, ErrLibraryChanged) || got != nil {
		t.Fatalf("changed category: %+v, %v", got, err)
	}
}
