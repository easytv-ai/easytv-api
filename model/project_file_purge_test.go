package model

import (
	"context"
	"database/sql/driver"
	"errors"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/gorm"
)

func TestProjectSourceFileLocksIncludeCoversInOrder(t *testing.T) {
	db, m := trackingDB(t)
	m.ExpectQuery("SELECT .id. FROM .storage_file. WHERE id IN .*ORDER BY id FOR UPDATE").
		WithArgs(2, 5, 6, 10).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(2).AddRow(5).AddRow(6).AddRow(10))
	if err := lockProjectSourceFiles(db, []Asset{{FileId: 10, CoverFileId: 5}, {FileId: 2}, {FileId: 6, CoverFileId: 2}}); err != nil {
		t.Fatal(err)
	}
}

func TestProjectFilePurgeRequiresExplicitConsent(t *testing.T) {
	db, _ := trackingDB(t)
	ctx := context.Background()
	if ids, err := ConfirmProjectFilePurge(ctx, 1, 0, 7, "", nil); err != ErrAssetCheckIncomplete || len(ids) != 0 {
		t.Fatalf("missing verification: %v %v", ids, err)
	}
	if ids, err := ConfirmProjectFilePurge(ctx, 1, 0, 7, "", func(StorageFile) bool { return true }); err != ErrProjectPurgeChanged || len(ids) != 0 {
		t.Fatalf("missing preview: %v %v", ids, err)
	}
	for _, m := range []manualProjectPurge{{}, {removeUnused: true}, {preview: true}} {
		if err := m.queueFiles(db, Project{Id: 7, UserId: 1}); err != nil || len(m.pending) != 0 {
			t.Fatalf("unexpected queue: %+v %v", m, err)
		}
	}
}

func TestProjectFilePurgeQueuesOnlyVerifiedOriginals(t *testing.T) {
	testConfirmedSourcePurge(t, purgeProjectSource)
}

func TestAssetConfirmedPurgeQueuesOnlyVerifiedOriginals(t *testing.T) {
	testConfirmedSourcePurge(t, purgeConfirmedSource)
}

func TestAssetConfirmedPurgeRejectsStandaloneIDs(t *testing.T) {
	old := DB
	DB, _ = trackingDB(t)
	t.Cleanup(func() { DB = old })
	for _, mode := range []purgeMode{purgeProjectSource, purgeConfirmedSource} {
		result, err := purgeAssets(context.Background(), 1, 0, []int{7}, mode, func(StorageFile) bool {
			t.Fatal("standalone request reached file verification")
			return false
		})
		if result != nil || !errors.Is(err, ErrAssetCheckIncomplete) {
			t.Fatalf("mode %d accepted a previously removed source: %+v %v", mode, result, err)
		}
	}
}

func testConfirmedSourcePurge(t *testing.T, mode purgeMode) {
	t.Helper()
	for _, name := range []string{"exclusive", "shared", "in-use", "unknown", "wrong-store", "binding-lost", "rollback"} {
		t.Run(name, func(t *testing.T) {
			db, m := trackingDB(t)
			a, f, r := purgeFixture()
			p := Project{Id: 9, UserId: a.UserId}
			// 两条路径都必须在锁定、删除回调和实际删除时重新限定来源和当前空间。
			ordinary := regexp.QuoteMeta("file_id>0 AND COALESCE(library_category,'')='' AND COALESCE(purpose,'')='' AND source IN (?,?,?,?)")
			sourceArgs := []driver.Value{"upload", "import", "generated", "compose"}
			reason, version := "manual", 1
			predicate := regexp.QuoteMeta("deleted_at IS NULL AND source_removed_at>0 AND source_remove_reason IN ('manual','project') AND NOT EXISTS(SELECT 1 FROM project p WHERE p.id=") +
				".*p.deleted_at IS NOT NULL" +
				".*" + ordinary + ".*" + regexp.QuoteMeta("retention_policy>0 OR (COALESCE(retention_policy,0)=0 AND COALESCE(source_expires_at,0)=0)")
			if mode == purgeProjectSource {
				reason = "project"
				predicate = regexp.QuoteMeta("project_id=0 AND origin_project_id=? AND deleted_at IS NULL AND source_remove_reason='project' AND source_removed_at>0 AND retention_policy>0") + ".*" + ordinary
				sourceArgs = append([]driver.Value{p.Id}, sourceArgs...)
			} else if name == "exclusive" {
				version = 0 // 已核验的历史来源也必须退役输出并排队。
			}
			lockArgs := append([]driver.Value{a.UserId, 0, a.Id}, sourceArgs...)
			deleteArgs := append(sourceArgs, a.Id, a.UserId, 0)
			deleteWhere := predicate + ".*id IN .*user_id=.*team_id="
			req := manualProjectPurge{removeUnused: true, confirmed: []int{a.Id}, canRemove: func(file StorageFile) bool {
				return name != "wrong-store" && file.Id == f.Id
			}}
			m.ExpectBegin()
			now := time.Now().Unix()
			// Even a brand-new removal, with a future fallback deadline, can be queued in this transaction.
			m.ExpectQuery("SELECT .* FROM .asset. WHERE .*user_id=.*team_id=.*id IN .*" + predicate + ".*ORDER BY id FOR UPDATE").
				WithArgs(lockArgs...).
				WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "file_id", "source", "url", "storage_key", "size", "origin_project_id", "source_remove_reason", "source_removed_at", "recycle_after", "retention_policy"}).
					AddRow(a.Id, a.UserId, a.FileId, a.Source, a.Url, a.StorageKey, a.Size, p.Id, reason, now, now+30*daySeconds, version))
			m.ExpectQuery("SELECT .* FROM .storage_file. WHERE id IN .*FOR UPDATE").WillReturnRows(mediaFileRows(f, FileReady, 0))
			refs := sqlmock.NewRows([]string{"owner_type", "owner_id", "active", "slot", "url_hash", "file_id"})
			if name != "binding-lost" {
				refs.AddRow(r.OwnerType, r.OwnerId, true, r.Slot, r.URLHash, r.FileId)
			}
			m.ExpectQuery("SELECT .* FROM .storage_file_ref. WHERE owner_type='asset'").WillReturnRows(refs)
			m.ExpectQuery("SELECT .* FROM .storage_file_ref. WHERE asset_id IN .*requires_asset").WillReturnRows(sqlmock.NewRows([]string{"asset_id"}))
			for _, table := range []string{"work", "skill", "subject", "subject_version", "canvas", "canvas_version", "canvas_workflow", "canvas_timeline", "generation_task", "generation_batch_item", "compose_job", "media_job"} {
				m.ExpectQuery("SELECT .* FROM ." + table + ". WHERE").WillReturnRows(sqlmock.NewRows([]string{"id"}))
			}
			flags := sqlmock.NewRows([]string{"id", "used", "project_retained", "released"})
			if name != "unknown" {
				// 确认移除最后入口时，项目保护本身不会阻止立即清理，实际引用仍会。
				flags.AddRow(a.Id, name == "in-use", mode == purgeConfirmedSource, now)
			}
			m.ExpectQuery("SELECT id,EXISTS.* AS used,.* AS released FROM .asset.").WillReturnRows(flags)
			if name == "exclusive" || name == "shared" || name == "rollback" {
				m.ExpectQuery("SELECT .* FROM .storage_file_ref. WHERE active=1 AND owner_type IN .*asset_id=.*COALESCE.asset_id,0.=0 AND file_id=").WillReturnRows(sqlmock.NewRows([]string{"id"}))
				m.ExpectExec("UPDATE .generation_batch. SET .*output_asset_id.*output_url").WillReturnResult(sqlmock.NewResult(0, 0))
				m.ExpectExec("UPDATE .asset_grant. SET").WillReturnResult(sqlmock.NewResult(0, 0))
				m.ExpectQuery("SELECT .* FROM .asset. WHERE .*" + deleteWhere + ".*FOR UPDATE").WithArgs(deleteArgs...).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(a.Id))
				m.ExpectExec("DELETE FROM .asset. WHERE .*" + deleteWhere).WithArgs(deleteArgs...).WillReturnResult(sqlmock.NewResult(0, 1))
				m.ExpectQuery("SELECT .* FROM .asset. WHERE id IN").WillReturnRows(sqlmock.NewRows([]string{"id"}))
				m.ExpectExec("UPDATE .storage_file_ref. SET").WillReturnResult(sqlmock.NewResult(0, 1))
				m.ExpectExec("INSERT INTO .storage_change.").WillReturnResult(sqlmock.NewResult(1, 1))
				m.ExpectQuery("SELECT EXISTS.*storage_file_ref.*asset_grant").WillReturnRows(sqlmock.NewRows([]string{"shared"}).AddRow(name == "shared"))
				switch name {
				case "shared":
					m.ExpectExec("UPDATE .storage_file. SET .*purge_reason.* WHERE id=.*state=").WillReturnResult(sqlmock.NewResult(0, 1))
				case "rollback":
					m.ExpectExec("UPDATE .storage_file. SET .*state.*object_identity").WillReturnResult(sqlmock.NewResult(0, 0))
				default:
					m.ExpectExec("UPDATE .storage_file. SET .*state.*object_identity").WillReturnResult(sqlmock.NewResult(0, 1))
				}
			}
			if name == "rollback" {
				m.ExpectRollback()
			} else {
				m.ExpectCommit()
			}
			batch := assetPurgeBatch{mode: mode, userID: a.UserId, teamID: 0, ids: []int{a.Id}, canRemove: req.canRemove}
			err := db.Transaction(func(tx *gorm.DB) error {
				if mode == purgeProjectSource {
					return req.queueFiles(tx, p)
				}
				return batch.execute(tx)
			})
			if name == "rollback" && !errors.Is(err, ErrAssetCheckIncomplete) || name != "rollback" && err != nil {
				t.Fatal("unexpected transaction outcome", err)
			}
			pending := req.pending
			if mode == purgeConfirmedSource {
				out := batch.result
				pending = out.PendingFileIDs
				if err == nil && (slices.Contains(out.Purged, a.Id) != (name == "exclusive" || name == "shared") ||
					slices.Contains(out.Queued, a.Id) != (name == "exclusive") ||
					slices.Contains(out.OriginalQueued, a.Id) != (name == "exclusive") ||
					slices.Contains(out.Retained, a.Id) != (name == "shared") ||
					slices.Contains(out.Protected, a.Id) != (name == "in-use" || name == "unknown") ||
					slices.Contains(out.Unresolved, a.Id) != (name == "wrong-store" || name == "binding-lost")) {
					t.Fatalf("unexpected classification: %+v", out)
				}
			}
			var want []int
			if name == "exclusive" {
				want = []int{f.Id}
			}
			if !slices.Equal(pending, want) {
				t.Fatalf("got file ids %v, want %v", pending, want)
			}
		})
	}
}
