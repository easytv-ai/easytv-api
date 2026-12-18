package model

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func purgeFixture() (Asset, StorageFile, StorageFileRef) {
	key := "2026/12/18/sample-item.png"
	a := Asset{Id: 77, UserId: 5, FileId: 12, Url: "/upload/" + key, Source: AssetSourceUpload, StorageKey: key, Size: 100}
	f := StorageFile{Id: 12, Provider: "local", Instance: "dir", URLHash: digest(a.Url), StorageKey: key, Size: 100, Checksum: digest("data"), State: FileReady}
	f.ObjectIdentity = digest(strings.Join([]string{f.Provider, f.Instance, f.Bucket, f.StorageKey}, "\x00"))
	r := StorageFileRef{OwnerType: "asset", OwnerId: a.Id, Slot: "original", FileId: f.Id, URLHash: f.URLHash, Active: true}
	return a, f, r
}

func TestPurgeBindingProof(t *testing.T) {
	a, f, r := purgeFixture()
	if !matchesPurgeBinding(a, f, r, false) {
		t.Fatal("valid binding rejected")
	}
	for i, mutate := range []func(*Asset, *StorageFile, *StorageFileRef){
		func(a *Asset, _ *StorageFile, _ *StorageFileRef) { a.StorageKey = "some-other-file" },
		func(a *Asset, _ *StorageFile, _ *StorageFileRef) { a.Size = 0 },
		func(_ *Asset, f *StorageFile, _ *StorageFileRef) { f.Instance = "changed" },
		func(_ *Asset, f *StorageFile, _ *StorageFileRef) { f.State = FileUnverified },
		func(_ *Asset, f *StorageFile, _ *StorageFileRef) { f.Checksum = "not-a-digest" },
		func(_ *Asset, _ *StorageFile, r *StorageFileRef) { r.Active = false },
		func(_ *Asset, _ *StorageFile, r *StorageFileRef) { r.OwnerId++ },
		func(_ *Asset, _ *StorageFile, r *StorageFileRef) { r.Slot = "cover" },
	} {
		x, y, z := a, f, r
		mutate(&x, &y, &z)
		if matchesPurgeBinding(x, y, z, false) {
			t.Fatalf("unsafe binding %d", i)
		}
	}
}

func TestPurgeBlocksNewRefsWhileRemoving(t *testing.T) {
	for _, state := range []string{FilePurgePending, FilePurgeHold, FilePurged} {
		db, m := trackingDB(t)
		a, f, _ := purgeFixture()
		refs := bindingSet{}
		refs.put("cover", 0, a.Url, false)
		m.ExpectQuery("SELECT .* FROM .storage_file. WHERE url_hash IN .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id", "url_hash", "state"}).AddRow(f.Id, f.URLHash, state))
		if err := (&storageProjection{}).resolveFileRefs(db, "skill", refs, true); !errors.Is(err, ErrAssetInTrash) {
			t.Fatal(state, err)
		}
	}
}

func TestCollectPendingRechecksAndStopsOnMismatch(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		shared, legacy, changed bool
		want                    string
	}{
		{"active_reference", true, false, false, FileReady},
		{"historical_url", false, true, false, FileReady},
		{"object_changed", false, false, true, FilePurgeHold},
		{"verified", false, false, false, FilePurged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, m := trackingDB(t)
			old := DB
			DB = db
			t.Cleanup(func() { DB = old })
			_, f, _ := purgeFixture()
			m.ExpectBegin()
			m.ExpectQuery("SELECT .* FROM .storage_file. WHERE .*state=.*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id", "provider", "instance", "bucket", "storage_key", "object_identity", "url_hash", "size", "checksum", "state"}).AddRow(f.Id, f.Provider, f.Instance, f.Bucket, f.StorageKey, f.ObjectIdentity, f.URLHash, f.Size, f.Checksum, FilePurgePending))
			m.ExpectQuery("SELECT EXISTS.*FROM storage_file_ref").WillReturnRows(sqlmock.NewRows([]string{"used"}).AddRow(tc.shared))
			if !tc.shared {
				m.ExpectQuery("SELECT EXISTS.*LOCATE.*canvas_version.*skill_version.*work_version").WillReturnRows(sqlmock.NewRows([]string{"used"}).AddRow(tc.legacy))
			}
			m.ExpectExec("UPDATE .storage_file. SET .*state.*object_identity").WillReturnResult(sqlmock.NewResult(0, 1))
			m.ExpectCommit()
			called := false
			got, err := collectPendingFile(context.Background(), f.Id, func(ctx context.Context, item StorageFile) error {
				called = true
				if tc.changed {
					return errors.New("changed")
				}
				return nil
			})
			if err != nil || got != tc.want || called != (!tc.legacy && !tc.shared) {
				t.Fatalf("state=%s called=%v err=%v", got, called, err)
			}
		})
	}
}

func TestPurgeRejectsUnknownAndCrossSpace(t *testing.T) {
	db, m := trackingDB(t)
	old := DB
	DB = db
	t.Cleanup(func() { DB = old })
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .asset. WHERE .*user_id=.*team_id=.*id IN .*deleted_at IS NOT NULL.*FOR UPDATE").WithArgs(5, 0, 77, "media").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	m.ExpectCommit()
	out, err := PurgeUserAssets(context.Background(), 5, 0, []int{77}, false, func(StorageFile) bool { return true })
	if err != nil || len(out.Purged) != 0 || len(out.Missing) != 1 {
		t.Fatalf("%+v %v", out, err)
	}
}

func TestCollectPendingManualOnlyClaimsRequestedIDs(t *testing.T) {
	db, m := trackingDB(t)
	old := DB
	DB = db
	t.Cleanup(func() { DB = old })
	remove := func(context.Context, StorageFile) error { t.Fatal("no pending IDs"); return nil }
	if _, _, err := CollectPendingFiles(context.Background(), remove, []int{}); err != nil {
		t.Fatal(err)
	}
	m.ExpectQuery("SELECT .* FROM .storage_file. WHERE state=.* AND id IN .* ORDER BY updated_at,id LIMIT 16").
		WithArgs(FilePurgePending, 7, 11).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	if _, _, err := CollectPendingFiles(context.Background(), remove, []int{7, 11}); err != nil {
		t.Fatal(err)
	}
}

func TestPurgeExpiryNeedsCurrentUserTrashEvent(t *testing.T) {
	db, m := trackingDB(t)
	old := DB
	DB = db
	t.Cleanup(func() { DB = old })
	m.ExpectExec("INSERT INTO storage_change .*SELECT 'asset',id,team_id,'trash_30d'.*UNIX_TIMESTAMP.*FROM asset WHERE team_id=.*AND id IN .*deleted_at IS NOT NULL").
		WithArgs(sqlmock.AnyArg(), 3, 21, 24).WillReturnResult(sqlmock.NewResult(1, 2))
	if err := markUserTrash(db, 3, []int{21, 24}); err != nil {
		t.Fatal(err)
	}
	m.ExpectQuery("SELECT .* FROM .asset. WHERE .*asset.deleted_at<=.*EXISTS.*ch.owner_id=asset.id AND ch.action='trash_30d' AND ch.team_id=asset.team_id AND ch.owner_version=ROUND[(]UNIX_TIMESTAMP[(]asset.deleted_at[)].*AND ch.created_at<=.*ORDER BY id LIMIT 32").
		WithArgs(0, "media", sqlmock.AnyArg(), sqlmock.AnyArg()).WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "team_id"}))
	next, err := PurgeExpiredUserTrash(context.Background(), 0, func(StorageFile) bool { t.Fatal("no eligible trash"); return false })
	if err != nil || next != 0 {
		t.Fatalf("cursor=%d err=%v", next, err)
	}
}

func TestPurgeTrashRequiresBothCurrentBindingsAndLegacyClearance(t *testing.T) {
	for _, tc := range []struct {
		name            string
		shared, unbound bool
	}{{"exclusive", false, false}, {"shared", true, false}, {"legacy", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			db, m := trackingDB(t)
			old := DB
			DB = db
			t.Cleanup(func() { DB = old })
			a, f, r := purgeFixture()
			m.ExpectBegin()
			m.ExpectQuery("SELECT .* FROM .asset. WHERE .*deleted_at IS NOT NULL.*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "file_id", "source", "url", "storage_key", "size"}).AddRow(a.Id, a.UserId, a.FileId, a.Source, a.Url, a.StorageKey, a.Size))
			m.ExpectQuery("SELECT .* FROM .storage_file. WHERE id IN .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id", "provider", "instance", "storage_key", "object_identity", "url_hash", "size", "checksum", "state"}).AddRow(f.Id, f.Provider, f.Instance, f.StorageKey, f.ObjectIdentity, f.URLHash, f.Size, f.Checksum, FileReady))
			refs := sqlmock.NewRows([]string{"owner_type", "owner_id", "active", "slot", "url_hash", "file_id"})
			if !tc.unbound {
				refs.AddRow(r.OwnerType, r.OwnerId, true, r.Slot, r.URLHash, r.FileId)
			}
			m.ExpectQuery("SELECT .* FROM .storage_file_ref. WHERE owner_type='asset'").WillReturnRows(refs)
			m.ExpectQuery("SELECT .* FROM .storage_file_ref. WHERE asset_id IN .*requires_asset").WillReturnRows(sqlmock.NewRows([]string{"asset_id"}))
			for _, table := range []string{"work", "skill", "subject", "subject_version", "canvas", "canvas_version", "canvas_workflow", "canvas_timeline", "generation_task", "generation_batch_item", "compose_job", "media_job"} {
				m.ExpectQuery("SELECT .* FROM ." + table + ". WHERE").WillReturnRows(sqlmock.NewRows([]string{"id"}))
			}
			if !tc.unbound {
				m.ExpectExec("DELETE FROM .asset_favorite. WHERE asset_id IN").WillReturnResult(sqlmock.NewResult(0, 0))
				m.ExpectExec("UPDATE .asset_grant. SET").WillReturnResult(sqlmock.NewResult(0, 0))
				m.ExpectQuery("SELECT .* FROM .asset. WHERE .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(a.Id))
				m.ExpectExec("DELETE FROM .asset. WHERE .*deleted_at IS NOT NULL").WillReturnResult(sqlmock.NewResult(0, 1))
				m.ExpectQuery("SELECT .* FROM .asset. WHERE id IN").WillReturnRows(sqlmock.NewRows([]string{"id"}))
				m.ExpectExec("UPDATE .storage_file_ref. SET").WillReturnResult(sqlmock.NewResult(0, 1))
				m.ExpectExec("INSERT INTO .storage_change.").WillReturnResult(sqlmock.NewResult(1, 1))
				m.ExpectQuery("SELECT EXISTS.*storage_file_ref.*asset_grant").WillReturnRows(sqlmock.NewRows([]string{"shared"}).AddRow(tc.shared))
				if !tc.shared {
					m.ExpectExec("UPDATE .storage_file. SET .*state.*object_identity").WillReturnResult(sqlmock.NewResult(0, 1))
				}
			}
			m.ExpectCommit()
			result, err := PurgeUserAssets(context.Background(), a.UserId, 0, []int{a.Id}, false, func(StorageFile) bool { return true })
			if err != nil || (len(result.Purged) > 0) == tc.unbound || (len(result.Unresolved) > 0) != tc.unbound ||
				(len(result.Retained) > 0) != tc.shared || (len(result.Queued) > 0) != (!tc.unbound && !tc.shared) {
				t.Fatalf("result=%+v err=%v", result, err)
			}
		})
	}
}
