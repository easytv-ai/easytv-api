package model

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func expectLockedQueuePolicy(m sqlmock.Sqlmock, revision int64, enabled bool, after int64) {
	m.ExpectQuery("SELECT .* FROM .asset_retention_policy. .*FOR SHARE").WillReturnRows(sqlmock.NewRows([]string{
		"revision", "enabled", "generated_days", "upload_days", "compose_days", "project_days", "media_days", "grace_days", "notice_days", "scan_minutes", "auto_after",
	}).AddRow(revision, enabled, 30, 90, 90, 30, 7, 30, 7, 60, after))
}

func TestRemovedSourceQueueHonorsPolicyAndRecentLegacyUse(t *testing.T) {
	m := useEnrollmentDB(t)
	now := time.Now().Unix()
	p := DefaultRetentionPolicy()
	p.Revision = 1
	defer currentRetention.Store(currentRetention.Load())
	currentRetention.Store(&p)
	for _, tc := range []struct {
		enabled     bool
		after       int64
		holdExpired bool
	}{{false, 0, true}, {true, now + daySeconds, true}, {true, now - 1, false}} {
		expectLockedQueuePolicy(m, 1, tc.enabled, tc.after)
		m.ExpectQuery("SELECT id,.* AS used,.* AS project_retained,.* AS released FROM .asset.").WillReturnRows(
			sqlmock.NewRows([]string{"id", "used", "project_retained", "released"}).
				AddRow(1, false, false, 0).AddRow(2, false, true, 0).AddRow(3, false, true, 0).
				AddRow(4, false, false, now-daySeconds).AddRow(5, true, false, 0))
		var rows []Asset
		for i, reason := range []string{"expired", "expired", "manual", "manual", "project", "manual"} {
			a := Asset{Id: i + 1, SourceRemoveReason: reason, SourceRemovedAt: now - 40*daySeconds, RetentionPolicy: 1}
			if a.Id == 4 {
				a.RetentionPolicy = 0
			}
			rows = append(rows, a)
		}
		held := map[int]bool{}
		if err := recheckSourceRetention(DB, rows, now, held); err != nil || held[1] != tc.holdExpired || !held[2] || held[3] || !held[4] || !held[5] || !held[6] {
			t.Fatalf("queue scope changed for %+v: %v %v", tc, held, err)
		}
	}
	m.ExpectQuery("SELECT .*FROM .asset. WHERE .*source_remove_reason IN .*manual.*project.*NOT EXISTS.*p.deleted_at IS NOT NULL.*source_remove_reason='expired'.*NOT EXISTS.*project p").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	if _, err := PurgeRemovedAssetSources(context.Background(), 0, nil); err != nil {
		t.Fatal(err)
	}
}

func TestRetainedQueueRechecksPolicyAndRetirement(t *testing.T) {
	for _, scenario := range []string{"changed", "off", "notice", "lost-binding", "still-shared", "released"} {
		t.Run(scenario, func(t *testing.T) {
			m := useEnrollmentDB(t)
			p := DefaultRetentionPolicy()
			p.Enabled, p.Revision = true, 1
			f := retryFixture()
			f.StorageRetryAt, f.State, f.PurgeReason = 0, FileReady, "referenced"
			m.ExpectQuery("SELECT .id. FROM .storage_file. WHERE .*purge_reason='referenced'.*updated_at<=.*LIMIT 32").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(f.Id))
			m.ExpectBegin()
			revision, after := int64(1), int64(0)
			if scenario == "changed" {
				revision++
			}
			if scenario == "notice" {
				after = time.Now().Unix() + daySeconds
			}
			expectLockedQueuePolicy(m, revision, scenario != "off", after)
			var want error
			switch scenario {
			case "changed":
				want = ErrRetentionConflict
			case "off", "notice":
				want = ErrPurgePaused
			default:
				m.ExpectQuery("SELECT .* FROM .storage_file. WHERE .*purge_reason='referenced'.*FOR UPDATE").WillReturnRows(retryRow(f))
				if scenario == "lost-binding" {
					expectRetired(m, 0)
				} else {
					expectRetired(m, 1)
					m.ExpectQuery("SELECT EXISTS.*canvas_draft.*asset_grant.*storage_file_ref b.*r.asset_id=b.owner_id.*g.from_asset_id=b.owner_id").WillReturnRows(sqlmock.NewRows([]string{"used"}).AddRow(scenario == "still-shared"))
				}
				if scenario == "released" {
					m.ExpectQuery("SELECT count.* FROM .storage_file_ref. WHERE .*updated_at>").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
					m.ExpectQuery("SELECT EXISTS.*LOCATE.*canvas_version.*work_version").WillReturnRows(sqlmock.NewRows([]string{"used"}).AddRow(false))
					m.ExpectExec("UPDATE .storage_file. SET .*state.*object_identity").WillReturnResult(sqlmock.NewResult(0, 1))
				}
			}
			if want != nil {
				m.ExpectRollback()
			} else {
				m.ExpectCommit()
			}
			_, err := RecheckRetainedFiles(context.Background(), 0, p, func(StorageFile) bool { return true })
			if !errors.Is(err, want) {
				t.Fatalf("got %v want %v", err, want)
			}
		})
	}
}

func TestPendingQueueRequiresReceiptAndPreservesPause(t *testing.T) {
	for _, scenario := range []string{"lost-binding", "paused", "read-failed"} {
		t.Run(scenario, func(t *testing.T) {
			m := useEnrollmentDB(t)
			f := retryFixture()
			f.State, f.StorageRetryAt, f.PurgeReason = FilePurgePending, 0, ""
			m.ExpectBegin()
			m.ExpectQuery("SELECT .* FROM .storage_file. WHERE .* FOR UPDATE").WillReturnRows(retryRow(f))
			reason := "binding_conflict"
			if scenario == "lost-binding" {
				expectRetired(m, 0)
			} else {
				expectRetired(m, 1)
				m.ExpectQuery("SELECT EXISTS.*canvas_draft.*asset_grant.*storage_file_ref b").WillReturnRows(sqlmock.NewRows([]string{"used"}).AddRow(false))
				m.ExpectQuery("SELECT EXISTS.*LOCATE.*canvas_version.*work_version").WillReturnRows(sqlmock.NewRows([]string{"used"}).AddRow(false))
				reason = "read_failed"
			}
			if scenario != "paused" {
				m.ExpectExec("UPDATE .storage_file. SET .*purge_reason.*state.*storage_retry_at.*object_identity").WithArgs(reason, FilePurgeHold, nil, sqlmock.AnyArg(), f.Id, FilePurgePending, f.ObjectIdentity).WillReturnResult(sqlmock.NewResult(0, 1))
			}
			m.ExpectCommit()
			state, err := collectPendingFile(context.Background(), f.Id, func(context.Context, StorageFile) error {
				if scenario == "lost-binding" {
					t.Fatal("missing receipt reached storage")
				}
				if scenario == "paused" {
					return ErrPurgePaused
				}
				return CheckRead
			})
			if err != nil || (scenario == "paused" && state != "") || (scenario != "paused" && state != FilePurgeHold) {
				t.Fatalf("state=%q err=%v", state, err)
			}
		})
	}
}

func TestLegacyRemovalNeedsVerifiedScopeBeforeRetiringOutputs(t *testing.T) {
	m := useEnrollmentDB(t)
	p := DefaultRetentionPolicy()
	p.Revision = 1
	defer currentRetention.Store(currentRetention.Load())
	currentRetention.Store(&p)
	now := time.Now().Unix()
	removed := []Asset{{Id: 10, SourceRemoveReason: "manual", SourceRemovedAt: now - 45*daySeconds},
		{Id: 11, SourceRemoveReason: "manual", SourceRemovedAt: now - 40*daySeconds}}
	expectLockedQueuePolicy(m, 1, false, 0)
	m.ExpectQuery("SELECT id,.* AS used,.* AS project_retained,.* AS released").WillReturnRows(
		sqlmock.NewRows([]string{"id", "used", "project_retained", "released"}).AddRow(10, false, false, 0).AddRow(11, false, false, 0))
	m.ExpectQuery("SELECT .id. FROM .asset. WHERE .*source_remove_reason='manual'.*source_expires_at.*team_member.*project.*asset_grant").WillReturnRows(
		sqlmock.NewRows([]string{"id"}).AddRow(10))
	held := map[int]bool{}
	if err := recheckSourceRetention(DB, removed, now, held); err != nil || held[10] || !held[11] {
		t.Fatalf("missing scope proof must retain source: %v %v", held, err)
	}
}

func TestAdminStorageReviewDatesReflectActiveProtection(t *testing.T) {
	m := useEnrollmentDB(t)
	p := DefaultRetentionPolicy()
	defer currentRetention.Store(currentRetention.Load())
	currentRetention.Store(&p)
	now := time.Now().Unix()
	items := make([]*Asset, 5)
	for i := range items {
		items[i] = &Asset{Id: i + 1, Source: AssetSourceUpload, RetentionPolicy: 1, SourceRemoveReason: "manual", SourceRemovedAt: now - 32*daySeconds, RecycleAfter: now - daySeconds}
	}
	items[1].SourceRemoveReason = "expired"
	items[4].SourceRemovedAt, items[4].SourceExpiresAt = 0, now+daySeconds
	for _, enabled := range []bool{false, true} {
		updated := p
		updated.Enabled, updated.AutoAfter = enabled, now+7*daySeconds
		currentRetention.Store(&updated)
		m.ExpectQuery("SELECT asset.id AS asset_id,.*canvas_draft.*AS draft_held.*FROM asset").WillReturnRows(
			sqlmock.NewRows([]string{"asset_id", "project_retained", "trashed_project", "draft_held", "released"}).
				AddRow(1, true, false, false, now).AddRow(2, false, false, false, 0).AddRow(3, true, true, false, 0).
				AddRow(4, false, false, true, now).AddRow(5, false, false, true, 0))
		rows, err := AdminAssetRetention(context.Background(), items)
		if err != nil || rows[1].ReviewAfter != now+30*daySeconds || rows[2].ExpiryPaused == enabled ||
			(enabled && rows[2].ReviewAfter != updated.AutoAfter) || (!enabled && rows[2].ReviewAfter != 0) ||
			rows[3].ReviewAfter != 0 || rows[4].ReviewAfter != 0 || rows[5].ExpiresAt != 0 {
			t.Fatalf("wrong admin expiry dates: %v %v", rows, err)
		}
	}
}

func TestStorageRetryDoesNotCountRetiredTaskOutputAsNewInput(t *testing.T) {
	m := useEnrollmentDB(t)
	f := retryFixture()
	m.ExpectQuery("SELECT EXISTS.*owner_type='asset'.*active=0.*asset_id.*file_id.*url_hash.*generation_task.*slot='result'.*compose_job.*output").WillReturnRows(
		sqlmock.NewRows([]string{"used"}).AddRow(false))
	m.ExpectQuery("SELECT EXISTS.*asset_grant.*active=1.*canvas_version.*work_version").WillReturnRows(
		sqlmock.NewRows([]string{"used"}).AddRow(false))
	if held, err := mediaFileUsage(DB, f, f.PurgeAssetId, false); err != nil || held {
		t.Fatal(held, err)
	}
	if err := retryHeldFile(context.Background(), f, func(context.Context, StorageFile) error { return ErrPurgePaused }); err != nil {
		t.Fatalf("pause must preserve existing retry: %v", err)
	}
}
