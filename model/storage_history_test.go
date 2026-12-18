package model

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestReconcileHistoricalAssets(t *testing.T) {
	for _, name := range []string{"new", "existing", "ref only", "permission", "read failed", "owner missing", "restored", "changed URL", "inactive", "alias", "checksum", "pending", "links changed", "save failed", "cover conflict"} {
		t.Run(name, func(t *testing.T) {
			db, m := trackingDB(t)
			old := DB
			DB = db
			t.Cleanup(func() { DB = old })
			a, f, _ := purgeFixture()
			a.Source = AssetSourceMedia
			a.CreatedAt = 100
			a.Purpose = AssetPurposeAuxiliary
			f.HistoricalStamp = digest("origin")
			if name == "ref only" {
				a.FileId = f.Id
			} else {
				a.FileId = 0
			}
			if name == "cover conflict" {
				a.CoverUrl = "/upload/sample_cover.jpg"
			}
			deleted := time.Unix(300, 0)
			row := func(changed bool) *sqlmock.Rows {
				var removed any = deleted
				url := a.Url
				if changed && name == "restored" {
					removed = nil
				}
				if changed && name == "changed URL" {
					url += "new"
				}
				return sqlmock.NewRows([]string{"id", "user_id", "source", "purpose", "storage_key", "file_id", "url", "cover_url", "size", "created_at", "deleted_at"}).
					AddRow(a.Id, a.UserId, a.Source, a.Purpose, a.StorageKey, a.FileId, url, a.CoverUrl, a.Size, a.CreatedAt, removed)
			}
			m.ExpectQuery("SELECT .* FROM .asset. WHERE id>.*media_purge_proof IS NULL.*NOT EXISTS.*original.*cover.*ORDER BY id LIMIT 4").WithArgs(0, sqlmock.AnyArg()).WillReturnRows(row(false))
			success := name == "new" || name == "existing" || name == "ref only"
			if name != "read failed" {
				m.ExpectBegin()
				user := sqlmock.NewRows([]string{"id"})
				if name != "owner missing" {
					user.AddRow(a.UserId)
				}
				m.ExpectQuery("SELECT .* FROM .user. WHERE .*id=.*status=1.*FOR UPDATE").WillReturnRows(user)
				if name != "owner missing" {
					m.ExpectQuery("SELECT .* FROM .asset. WHERE id=.*FOR UPDATE").WillReturnRows(row(true))
				}
				if name != "owner missing" && name != "restored" && name != "changed URL" {
					refs := sqlmock.NewRows([]string{"id", "owner_id", "owner_type", "slot", "url_hash", "active", "file_id"})
					if name == "inactive" || name == "existing" || name == "links changed" {
						id := 0
						if name == "links changed" {
							id = f.Id + 1
						}
						refs.AddRow(1, a.Id, "asset", "original", f.URLHash, name != "inactive", id)
					}
					m.ExpectQuery("SELECT .* FROM .storage_file_ref. WHERE owner_type='asset'.*FOR UPDATE").WillReturnRows(refs)
					if name != "inactive" && name != "permission" {
						matches := sqlmock.NewRows([]string{"id", "state", "url_hash", "checksum", "object_identity", "size", "provider", "instance", "storage_key"})
						adding := name == "new" || name == "save failed" || name == "cover conflict"
						if !adding {
							state, hash := FileReady, f.Checksum
							if name == "checksum" {
								hash = digest("different")
							}
							if name == "pending" {
								state = FilePurgePending
							}
							matches.AddRow(f.Id, state, f.URLHash, hash, f.ObjectIdentity, f.Size, f.Provider, f.Instance, f.StorageKey)
							if name == "alias" {
								matches.AddRow(25, state, f.URLHash, hash, f.ObjectIdentity, f.Size, f.Provider, f.Instance, f.StorageKey)
							}
						}
						m.ExpectQuery("SELECT .* FROM .storage_file. WHERE .*object_identity=.*url_hash=.*storage_key=.*FOR UPDATE").WillReturnRows(matches)
						if adding {
							m.ExpectExec("INSERT INTO .storage_file. .*historical_stamp").WillReturnResult(sqlmock.NewResult(int64(f.Id), 1))
						}
						if name == "existing" || name == "ref only" {
							m.ExpectExec("UPDATE .storage_file. SET .historical_stamp.=. WHERE id=.*state=.*COALESCE").WithArgs(f.HistoricalStamp, f.Id, FileReady).WillReturnResult(sqlmock.NewResult(0, 1))
						}
						if adding || name == "ref only" {
							m.ExpectExec("INSERT INTO .storage_file_ref.").WillReturnResult(sqlmock.NewResult(2, 1))
						}
						if name == "existing" {
							m.ExpectExec("UPDATE .storage_file_ref. SET .*file_id.*WHERE id=.*active=1").WillReturnResult(sqlmock.NewResult(0, 1))
						}
						if name == "cover conflict" {
							m.ExpectQuery("SELECT .* FROM .storage_file. WHERE .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id", "state"}).AddRow(32, FilePurgeHold))
						}
						if success || name == "save failed" {
							m.ExpectExec("UPDATE .asset. SET .*storage_check.*storage_checked_at.* WHERE id=").WillReturnResult(sqlmock.NewResult(0, 1))
						}
						if success || name == "save failed" {
							log := m.ExpectExec("INSERT INTO .storage_change.")
							if name == "save failed" {
								log.WillReturnError(errors.New("offline"))
							} else {
								log.WillReturnResult(sqlmock.NewResult(7, 1))
							}
						}
					}
				}
				if success {
					m.ExpectCommit()
				} else {
					m.ExpectRollback()
				}
			}
			if !success {
				reasons := map[string]string{
					"permission": "destination", "read failed": "read_failed", "owner missing": "owner_scope", "restored": "asset_changed", "changed URL": "asset_changed",
					"inactive": "binding_conflict", "alias": "multiple_files", "checksum": "file_conflict", "pending": "file_conflict", "links changed": "file_conflict",
					"save failed": "database", "cover conflict": "file_conflict",
				}
				m.ExpectExec("UPDATE asset SET storage_check=.*storage_checked_at=.*WHERE id=").WithArgs(reasons[name], sqlmock.AnyArg(), a.Id, a.UserId, a.TeamId, a.FileId, a.CoverFileId, deleted, "", 0).WillReturnResult(sqlmock.NewResult(0, 1))
			}
			next, n, held, err := ReconcileHistoricalAssets(context.Background(), 0, func(_ context.Context, item Asset) ([]StorageFile, error) {
				if !item.DeletedAt.Valid || item.Id != a.Id {
					t.Fatal("lost historical state")
				}
				if name == "read failed" {
					return nil, errors.New("offline")
				}
				proof := f
				proof.Id = 0
				if name == "cover conflict" {
					cover := proof
					cover.URLHash = digest(a.CoverUrl)
					return []StorageFile{proof, cover}, nil
				}
				return []StorageFile{proof}, nil
			}, func(StorageFile) bool { return name != "permission" })
			if next != 0 || (err != nil) != (name == "save failed") || (n == 1) != success || n+held != 1 {
				t.Fatal(next, n, held, err)
			}
		})
	}
}

func TestHistoricalPreflightHoldsAssetAndCover(t *testing.T) {
	db, m := trackingDB(t)
	old := DB
	DB = db
	t.Cleanup(func() { DB = old })
	a, f, _ := purgeFixture()
	m.ExpectQuery("SELECT .* FROM .asset. WHERE .*media_purge_proof.*ORDER BY id LIMIT 8").
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "file_id", "cover_file_id"}).AddRow(a.Id, a.UserId, f.Id, 15))
	m.ExpectQuery("SELECT .* FROM .storage_file. WHERE id IN").WithArgs(f.Id, 15).
		WillReturnRows(mediaFileRows(f, FileReady, 0).AddRow(15, f.Provider, f.Instance, f.StorageKey, f.ObjectIdentity, f.URLHash, f.Size, f.Checksum, FileReady, 0))
	m.ExpectExec("UPDATE asset SET storage_check=.*storage_checked_at=.*WHERE id=").WillReturnResult(sqlmock.NewResult(0, 1))
	checked := 0
	next, err := PurgeExpiredMedia(context.Background(), 0, func(item StorageFile) bool { checked++; return item.Id == f.Id })
	if next != 0 || err != nil || checked != 2 {
		t.Fatal(next, err, checked)
	}
}

func TestHistoricalRegistrationDoesNotAuthorizeDeletion(t *testing.T) {
	a, _, _ := purgeFixture()
	a.CreatedAt = 100
	for _, source := range []string{AssetSourceUpload, AssetSourceGenerated, AssetSourceCompose} {
		a.Source = source
		if !historicalAssetEligible(a) || a.dueForRecycle(999999, true) || mediaPurgeEligible(a, time.Now()) {
			t.Fatal(source)
		}
	}
	for _, edit := range []func(*Asset){
		func(a *Asset) { a.ImportFrom = 9 }, func(a *Asset) { a.Source = AssetSourceImport }, func(a *Asset) { a.UserId = 0 },
		func(a *Asset) { a.MediaReviewedAt = 13 }, func(a *Asset) { a.MediaPurgeProof = "old" }, func(a *Asset) { a.Size = 0 },
		func(a *Asset) { a.Purpose = "unknown" }, func(a *Asset) { a.CoverFileId = 7 },
	} {
		x := a
		edit(&x)
		if historicalAssetEligible(x) {
			t.Fatal(x)
		}
	}
}
