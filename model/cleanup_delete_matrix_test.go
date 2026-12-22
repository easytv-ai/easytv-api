package model

import (
	"context"
	"errors"
	"github.com/DATA-DOG/go-sqlmock"
	"testing"
	"time"
)

// 模拟存储删除成功后数据库写失败。重启只能复核，不能把对象缺失记作本次成功。
func TestDeleteMatrixPendingCommitFailure(t *testing.T) {
	m := useEnrollmentDB(t)
	f := retryFixture()
	f.State, f.PurgeReason, f.StorageRetryAt = FilePurgePending, "", 0
	discover := func(locked bool) {
		t.Helper()
		m.ExpectQuery("SELECT .id. FROM .storage_file. WHERE state=.* AND id IN .* ORDER BY updated_at,id LIMIT 16").WithArgs(FilePurgePending, f.Id).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(f.Id))
		m.ExpectBegin()
		lock := m.ExpectQuery("SELECT .* FROM .storage_file. WHERE .* FOR UPDATE")
		if !locked {
			lock.WillReturnRows(sqlmock.NewRows([]string{"id"}))
			return
		}
		lock.WillReturnRows(retryRow(f))
		expectRetired(m, 1)
		m.ExpectQuery("SELECT EXISTS.*canvas_draft.*asset_grant.*storage_file_ref b").WillReturnRows(sqlmock.NewRows([]string{"used"}).AddRow(false))
		m.ExpectQuery("SELECT EXISTS.*LOCATE.*canvas_version.*work_version").WillReturnRows(sqlmock.NewRows([]string{"used"}).AddRow(false))
	}
	update := func(reason, state string) *sqlmock.ExpectedExec {
		return m.ExpectExec("UPDATE .storage_file. SET .*purge_reason.*state.*storage_retry_at.*object_identity").WithArgs(reason, state, nil, sqlmock.AnyArg(), f.Id, FilePurgePending, f.ObjectIdentity)
	}
	calls := 0
	collect := func(ids []int) (int, int, error) {
		return CollectPendingFiles(context.Background(), func(_ context.Context, current StorageFile) error {
			calls++
			if current.Id != f.Id {
				t.Fatal("wrong object")
			}
			if calls > 1 {
				return CheckMissing
			}
			return nil
		}, ids)
	}
	if _, _, err := collect(make([]int, FilePurgeBatchSize+1)); !errors.Is(err, ErrAssetCheckIncomplete) {
		t.Fatalf("over-limit request: %v", err)
	}
	ids := []int{f.Id}
	dbFailure := errors.New("simulated write failure")
	discover(true)
	update("removed", FilePurged).WillReturnError(dbFailure)
	m.ExpectRollback()
	m.ExpectExec("UPDATE storage_file SET purge_reason=.*updated_at=.* WHERE id=.* AND state=").WithArgs("database", sqlmock.AnyArg(), f.Id, FilePurgePending).WillReturnResult(sqlmock.NewResult(0, 1))
	if done, held, err := collect(ids); !errors.Is(err, dbFailure) || done != 0 || held != 0 || calls != 1 {
		t.Fatalf("failed transaction: done=%d held=%d calls=%d err=%v", done, held, calls, err)
	}
	discover(true)
	update("object_missing", FilePurgeHold).WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectCommit()
	if done, held, err := collect(ids); err != nil || done != 0 || held != 1 || calls != 2 {
		t.Fatalf("after restart: done=%d held=%d calls=%d err=%v", done, held, calls, err)
	}
	// 另一个节点先行消费的文件在锁内不再符合条件。
	discover(false)
	m.ExpectCommit()
	if done, held, err := collect(ids); err != nil || done != 0 || held != 0 || calls != 2 {
		t.Fatalf("duplicate claim: done=%d held=%d calls=%d err=%v", done, held, calls, err)
	}
}

func TestDeleteMatrixAutomaticSweep(t *testing.T) {
	for _, job := range []struct {
		name, scan string
		run        func(context.Context, RetentionPolicy, int) (int, error)
	}{
		{"source", "SELECT .id. FROM .asset. WHERE .*retention_policy>0.*source_expires_at.*project_id.*NOT EXISTS.*project p.*library_category.*LIMIT 50", SweepAssetSources},
		{"retry_media", "SELECT .id. FROM .generation_task. WHERE .*retry_media_days>0.*result_expired=0.*failed.*cancelled.*points_frozen=0.*active=1.*LIMIT 50", SweepRetryMedia},
	} {
		for _, scenario := range []string{"paused", "notice", "stale_policy", "paused_before_lock", "notice_before_lock"} {
			t.Run(job.name+"/"+scenario, func(t *testing.T) {
				m := useEnrollmentDB(t)
				p := DefaultRetentionPolicy()
				p.Enabled, p.Revision = true, 1
				future := time.Now().Unix() + daySeconds
				want := ErrPurgePaused
				switch scenario {
				case "paused":
					p.Enabled = false
				case "notice":
					p.AutoAfter = future
				default:
					m.ExpectQuery(job.scan).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(27))
					m.ExpectBegin()
					switch scenario {
					case "stale_policy":
						expectLockedQueuePolicy(m, 2, true, 0)
						want = ErrRetentionConflict
					case "paused_before_lock":
						expectLockedQueuePolicy(m, 1, false, 0)
					case "notice_before_lock":
						expectLockedQueuePolicy(m, 1, true, future)
					}
					m.ExpectRollback()
				}
				if _, err := job.run(context.Background(), p, 13); !errors.Is(err, want) {
					t.Fatalf("got %v want %v", err, want)
				}
			})
		}
	}
}
