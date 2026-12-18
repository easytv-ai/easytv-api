package model

import (
	"context"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func retryDB(t *testing.T) sqlmock.Sqlmock {
	db, m := trackingDB(t)
	old := DB
	DB = db
	t.Cleanup(func() { DB = old })
	return m
}

func TestStorageRetryQueueOnlyMarksCurrentFailure(t *testing.T) {
	m := retryDB(t)
	ctx := context.Background()
	check := StorageRetryRequest{"unverified", 77, 100, "read_failed"}
	file := StorageRetryRequest{FilePurgeHold, 12, 101, "delete_failed"}
	for _, batch := range [][]StorageRetryRequest{nil, make([]StorageRetryRequest, 21), {check, {"protected", 1, 100, "referenced"}}, {{"unverified", 0, 1, "x"}}} {
		if _, err := QueueStorageRetries(ctx, batch); !errors.Is(err, ErrStorageRetryInput) {
			t.Fatal(err)
		}
	}
	m.ExpectBegin()
	m.ExpectExec("UPDATE asset SET storage_retry_at=.+ WHERE id=.+ AND storage_retry_at IS NULL AND storage_checked_at=.+ AND storage_check=.+ AND storage_check NOT IN").
		WithArgs(sqlmock.AnyArg(), 77, 100, "read_failed").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectExec("UPDATE storage_file SET storage_retry_at=.+ WHERE id=.+ AND storage_retry_at IS NULL AND state='purge_hold' AND updated_at=.+ AND purge_reason=.+ AND purge_asset_id>0.*purge_slot IN").
		WithArgs(sqlmock.AnyArg(), 12, 101, "delete_failed").WillReturnResult(sqlmock.NewResult(0, 0))
	m.ExpectCommit()
	got, err := QueueStorageRetries(ctx, []StorageRetryRequest{check, check, file, {FilePurgeHold, 13, 102, "object_missing"}})
	if err != nil || got.Queued != 1 || got.Skipped != 3 {
		t.Fatal(got, err)
	}
}

func TestStorageRetryEligibility(t *testing.T) {
	item := StorageActivityItem{Status: FilePurgeHold, AssetId: 77, FileId: 12, UserId: 5, Slot: "cover", OccurredAt: 100, Reason: "delete_failed"}
	if !item.canRetry() {
		t.Fatal("eligible hold")
	}
	for _, change := range []func(*StorageActivityItem){
		func(r *StorageActivityItem) { r.AssetId = 0 },
		func(r *StorageActivityItem) { r.Slot = "shared" },
		func(r *StorageActivityItem) { r.RetryAt = 123 },
		func(r *StorageActivityItem) { r.Reason = "object_changed" },
		func(r *StorageActivityItem) { r.Reason = "object_missing" },
		func(r *StorageActivityItem) { r.Reason = "unknown" },
		func(r *StorageActivityItem) { r.Status = "waiting" },
		func(r *StorageActivityItem) { r.Status = "protected" },
		func(r *StorageActivityItem) { r.Status = FilePurged },
	} {
		r := item
		change(&r)
		if r.canRetry() {
			t.Fatalf("unsafe eligibility %+v", r)
		}
	}
}

func TestStorageRetryChecksKeepNormalEligibilityAndScope(t *testing.T) {
	m := retryDB(t)
	m.ExpectQuery("SELECT .id. FROM .asset. WHERE storage_retry_at>0.*LIMIT 4").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(77))
	for _, filter := range []string{"created_at>0.*media_purge_proof IS NULL.*storage_file_ref", "deleted_at IS NOT NULL AND media_purge_proof IS NULL.*trash_30d", "deleted_at<=.*media_purge_proof IS NOT NULL.*media_reviewed_at<=.*media_purge_proof=SHA2"} {
		m.ExpectQuery("SELECT .* FROM .asset. WHERE .*id IN .*storage_retry_at>0.*storage_checked_at<=storage_retry_at.*" + filter).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	}
	m.ExpectExec("UPDATE asset SET storage_retry_at=NULL WHERE id IN .*storage_retry_at<=").WithArgs(77, sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 1))
	deny := func(StorageFile) bool { t.Fatal("ineligible asset"); return false }
	err := RetryStorageChecks(context.Background(), func(context.Context, Asset) ([]StorageFile, error) { t.Fatal("unexpected probe"); return nil, nil }, deny, deny)
	if err != nil {
		t.Fatal(err)
	}
}

func retryFixture() StorageFile {
	a, f, r := purgeFixture()
	f.UpdatedAt, f.StorageRetryAt = 100, 120
	f.PurgeAssetId, f.PurgeUserId, f.PurgeSlot = a.Id, a.UserId, r.Slot
	f.State, f.PurgeReason = FilePurgeHold, "delete_failed"
	return f
}

func retryRow(f StorageFile) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"id", "provider", "instance", "storage_key", "url_hash", "object_identity", "size", "checksum", "state", "purge_asset_id", "purge_user_id", "purge_slot", "purge_reason", "updated_at", "storage_retry_at"}).
		AddRow(f.Id, f.Provider, f.Instance, f.StorageKey, f.URLHash, f.ObjectIdentity, f.Size, f.Checksum, f.State, f.PurgeAssetId, f.PurgeUserId, f.PurgeSlot, f.PurgeReason, f.UpdatedAt, f.StorageRetryAt)
}

func expectRetired(m sqlmock.Sqlmock, n int) {
	m.ExpectQuery("SELECT count.* FROM .storage_file_ref. WHERE owner_type='asset' AND owner_id=.* AND slot=.* AND file_id=.* AND url_hash=.* AND active=0").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(n))
}

func TestStorageRetryHeldRequiresOriginalBindingAndCurrentObject(t *testing.T) {
	for _, test := range []struct{ name, reason string }{
		{"exclusive", ""}, {"changed", "object_changed"}, {"missing", "object_missing"}, {"unbound", "binding_conflict"}, {"recent", "retry_referenced"}, {"legacy", "retry_referenced"}, {"moved", "object_changed"}, {"error", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := retryDB(t)
			f := retryFixture()
			current := f
			if test.name == "moved" {
				current.Checksum = digest("another object")
			}
			m.ExpectBegin()
			m.ExpectQuery("SELECT .* FROM .storage_file. WHERE id=.* AND state=.* AND storage_retry_at=.* FOR UPDATE").WithArgs(12, FilePurgeHold, 120).WillReturnRows(retryRow(current))
			switch test.name {
			case "unbound":
				expectRetired(m, 0)
			case "changed", "missing", "moved":
			default:
				expectRetired(m, 1)
				m.ExpectQuery("SELECT EXISTS.*storage_file_ref.*asset_grant").WillReturnRows(sqlmock.NewRows([]string{"used"}).AddRow(false))
				expectMediaFileUsage(m, test.name)
			}
			if test.name == "error" {
				m.ExpectRollback()
			} else {
				if test.reason != "" {
					m.ExpectExec("UPDATE .storage_file. SET .*storage_retry_at.* WHERE id=.*state=.*object_identity=").WithArgs(test.reason, FilePurgeHold, nil, sqlmock.AnyArg(), 12, FilePurgeHold, f.ObjectIdentity).WillReturnResult(sqlmock.NewResult(0, 1))
				} else {
					m.ExpectExec("UPDATE .storage_file. SET .*purge_asset_id.* WHERE id=.*state=.*object_identity=").WithArgs(77, nil, "original", 0, 5, FilePurgePending, sqlmock.AnyArg(), 12, FilePurgeHold, f.ObjectIdentity).WillReturnResult(sqlmock.NewResult(0, 1))
				}
				m.ExpectCommit()
			}
			err := retryHeldFile(context.Background(), f, func(context.Context, StorageFile) error {
				switch test.name {
				case "changed":
					return CheckChanged
				case "missing":
					return CheckMissing
				}
				return nil
			})
			if (err != nil) != (test.name == "error") {
				t.Fatal(err)
			}
		})
	}
}

func TestStorageRetryEndsFailedAttemptWithoutRequeue(t *testing.T) {
	m := retryDB(t)
	f := retryFixture()
	m.ExpectQuery("SELECT .* FROM .storage_file. WHERE state=.* AND storage_retry_at>0.*LIMIT 4").WillReturnRows(retryRow(f))
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .storage_file. WHERE id=.* FOR UPDATE").WillReturnRows(retryRow(f))
	m.ExpectQuery("SELECT count.* FROM .storage_file_ref.").WillReturnError(errors.New("unavailable"))
	m.ExpectRollback()
	m.ExpectExec("UPDATE storage_file SET storage_retry_at=NULL, purge_reason='database', updated_at=.* WHERE id=.* AND state=.* AND storage_retry_at=.*updated_at=.*object_identity=.*purge_reason=").
		WithArgs(sqlmock.AnyArg(), 12, FilePurgeHold, 120, 100, f.ObjectIdentity, "delete_failed").WillReturnResult(sqlmock.NewResult(0, 1))
	if err := RetryHeldFiles(context.Background(), func(context.Context, StorageFile) error { return nil }); err == nil {
		t.Fatal("expected failed binding lookup")
	}
}

func TestStorageRetryCheckAgainAtConsumption(t *testing.T) {
	m := retryDB(t)
	f := retryFixture()
	f.State, f.PurgeReason = FilePurgePending, ""
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .storage_file. WHERE id=.* AND state=.* FOR UPDATE").WillReturnRows(retryRow(f))
	expectRetired(m, 1)
	m.ExpectQuery("SELECT EXISTS.*storage_file_ref.*asset_grant").WillReturnRows(sqlmock.NewRows([]string{"used"}).AddRow(false))
	expectMediaFileUsage(m, "legacy")
	m.ExpectExec("UPDATE .storage_file. SET .*storage_retry_at.* WHERE id=.*state=.*object_identity=").WithArgs("referenced", FileReady, nil, sqlmock.AnyArg(), 12, FilePurgePending, f.ObjectIdentity).WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectCommit()
	next, err := collectPendingFile(context.Background(), 12, func(context.Context, StorageFile) error {
		t.Fatal("must never attempt deletion after late reference")
		return nil
	})
	if err != nil || next != FileReady {
		t.Fatal(next, err)
	}
}
