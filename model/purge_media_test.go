package model

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/gorm"
)

func TestMediaPurgeEligibility(t *testing.T) {
	a := recycleFixture()
	a.MediaPurgeProof = digest("proof")
	a.DeletedAt = gorm.DeletedAt{Valid: true, Time: time.Unix(a.RecycleAfter, 0)}
	now := a.DeletedAt.Time.Add(trashRetention)
	if !mediaPurgeEligible(a, now) || mediaPurgeEligible(a, now.Add(-time.Nanosecond)) {
		t.Fatal("must preserve the full post-trash grace period")
	}
	for i, edit := range []func(*Asset){
		func(x *Asset) { x.Source = AssetSourceUpload },
		func(x *Asset) { x.Source = AssetSourceGenerated },
		func(x *Asset) { x.Source = AssetSourceCompose },
		func(x *Asset) { x.ImportFrom = 13 },
		func(x *Asset) { x.LibraryCategory = "prop" },
		func(x *Asset) { x.Purpose = "unknown" },
		func(x *Asset) { x.Purpose = "project" },
		func(x *Asset) { x.DeletedAt.Valid = false },
		func(x *Asset) { x.RecycleAfter++ },
		func(x *Asset) { x.MediaPurgeProof = "" },
		func(x *Asset) { x.TaskId = 5 },
		func(x *Asset) { x.OutputKey = new(string) },
		func(x *Asset) { x.FileId = 0 },
	} {
		x := a
		edit(&x)
		if mediaPurgeEligible(x, now) {
			t.Fatalf("unexpected candidate %d", i)
		}
	}
}

func TestHistoricalReviewHasIndependentGrace(t *testing.T) {
	a := recycleFixture()
	a.DeletedAt = gorm.DeletedAt{Valid: true, Time: time.Unix(a.CreatedAt+1, 0)}
	a.RecycleAfter = 0
	reviewed := a.CreatedAt + MediaRetentionSeconds
	if validMediaOrigin(a, reviewed-1, true) || !validMediaOrigin(a, reviewed, true) {
		t.Fatal("invalid origin age")
	}
	a.MediaReviewedAt = reviewed
	a.MediaPurgeProof = digest("review")
	expiry := time.Unix(reviewed, 0).Add(trashRetention)
	if mediaPurgeEligible(a, expiry.Add(-time.Second)) || !mediaPurgeEligible(a, expiry) {
		t.Fatal("old deletion date shortened grace")
	}
	a.Purpose = AssetPurposeAuxiliary
	if !mediaPurgeEligible(a, expiry) {
		t.Fatal("verified attachment not eligible")
	}
	a.Source = AssetSourceUpload
	if mediaPurgeEligible(a, expiry) {
		t.Fatal("ordinary upload")
	}
}

func TestAvatarReferenceBlocksPurgeRace(t *testing.T) {
	db, m := trackingDB(t)
	a, f, _ := purgeFixture()
	p := storageProjection{Setting: `{"avatar":"` + a.Url + `?size=96"}`}
	refs, partial := p.bindings("user")
	if partial || refs["avatar.base"].URLHash != f.URLHash || refs["avatar"].URLHash != digest(a.Url+"?size=96") {
		t.Fatal(refs)
	}
	m.ExpectQuery("SELECT .* FROM .storage_file. WHERE url_hash IN .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id", "url_hash", "state"}).AddRow(f.Id, f.URLHash, FilePurgePending))
	if err := p.resolveFileRefs(db, "user", refs, false); !errors.Is(err, ErrAssetInTrash) {
		t.Fatal(err)
	}
	p.Setting = "{"
	if _, partial = p.bindings("user"); !partial {
		t.Fatal("malformed settings must preserve old bindings")
	}
}

func TestMediaPurgeRequiresAutomaticReceipt(t *testing.T) {
	db, m := trackingDB(t)
	old := DB
	DB = db
	t.Cleanup(func() { DB = old })
	m.ExpectExec("UPDATE asset SET media_purge_proof=SHA2.*user_id,team_id,project_id,file_id.*DATE_FORMAT.*deleted_at.*WHERE user_id=.*team_id=.*id IN .*deleted_at IS NOT NULL AND source='media'.*purpose.*library_category.*import_from=0").
		WithArgs(5, 0, 77).WillReturnResult(sqlmock.NewResult(0, 1))
	if err := markMediaTrash(db, 5, 0, []int{77}); err != nil {
		t.Fatal(err)
	}
	m.ExpectQuery("SELECT .* FROM .asset. WHERE .*deleted_at<=.*media_purge_proof IS NOT NULL.*source='media'.*auxiliary.*media_reviewed_at<=.* AND media_purge_proof=SHA2.*DATE_FORMAT.*ORDER BY id LIMIT 8").
		WithArgs(11, sqlmock.AnyArg(), sqlmock.AnyArg()).WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "team_id"}))
	next, err := PurgeExpiredMedia(context.Background(), 11, func(StorageFile) bool { t.Fatal("no receipt"); return false })
	if err != nil || next != 0 {
		t.Fatal(next, err)
	}
}

func mediaFileRows(f StorageFile, state string, mediaID int) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"id", "provider", "instance", "storage_key", "object_identity", "url_hash", "size", "checksum", "state", "purge_media_id"}).
		AddRow(f.Id, f.Provider, f.Instance, f.StorageKey, f.ObjectIdentity, f.URLHash, f.Size, f.Checksum, state, mediaID)
}

func expectMediaFileUsage(m sqlmock.Sqlmock, name string) {
	m.ExpectQuery("SELECT EXISTS.*storage_file_ref.*updated_at.*owner_type='asset'").WillReturnRows(sqlmock.NewRows([]string{"used"}).AddRow(name == "recent"))
	if name == "recent" {
		return
	}
	history := m.ExpectQuery("SELECT EXISTS.*asset_favorite.*canvas_version.*REGEXP.*generation_batch.*output_asset_id.*shot_review.*skill_version.*cover_asset_id.*JSON_EXTRACT.*avatar.*work_version")
	if name == "error" {
		history.WillReturnError(errors.New("unavailable"))
		return
	}
	history.WillReturnRows(sqlmock.NewRows([]string{"used"}).AddRow(name == "legacy"))
}

func TestMediaPurgeRollsBackSharedFiles(t *testing.T) {
	for _, name := range []string{"exclusive", "shared", "recent", "legacy", "error", "favorite", "unverified cover", "shared cover", "review", "review shared", "avatar", "unused attachment", "reviewed attachment"} {
		t.Run(name, func(t *testing.T) {
			db, m := trackingDB(t)
			old := DB
			DB = db
			t.Cleanup(func() { DB = old })
			a, f, r := purgeFixture()
			a.Source = AssetSourceMedia
			deleted := time.Now().Add(-trashRetention - time.Hour)
			a.CreatedAt = deleted.Unix() - MediaRetentionSeconds
			a.RecycleAfter = deleted.Unix()
			a.MediaPurgeProof = digest("proof")
			mode := purgeMedia
			match := "media_purge_proof=SHA2"
			switch name {
			case "review", "review shared":
				a.MediaPurgeProof = ""
				a.RecycleAfter = 0
				mode = reviewMedia
				match = "media_purge_proof IS NULL.*media_reviewed_at IS NULL.*NOT EXISTS.*trash_30d"
			case "avatar", "unused attachment", "reviewed attachment":
				a.Purpose = AssetPurposeAuxiliary
				if name == "reviewed attachment" {
					a.MediaReviewedAt = deleted.Unix() + 1
					a.RecycleAfter = 0
				}
			}
			fileRows := mediaFileRows(f, FileReady, 0)
			refs := func() *sqlmock.Rows {
				return sqlmock.NewRows([]string{"owner_type", "owner_id", "active", "slot", "url_hash", "file_id"}).AddRow(r.OwnerType, r.OwnerId, true, r.Slot, r.URLHash, r.FileId)
			}
			owned := refs()
			if name == "unverified cover" || name == "shared cover" {
				a.CoverUrl = "/upload/sample-cover.jpg"
				a.CoverFileId = 14
				if name == "shared cover" {
					key := "sample-cover.jpg"
					fileRows.AddRow(14, "local", "dir", key, digest("local\x00dir\x00\x00"+key), digest(a.CoverUrl), 100, digest("cover"), FileReady, 0)
					owned.AddRow("asset", a.Id, true, "cover", digest(a.CoverUrl), 14)
				}
			}
			m.ExpectBegin()
			m.ExpectQuery("SELECT .* FROM .user. WHERE .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(a.UserId))
			m.ExpectQuery("SELECT .* FROM .asset. WHERE .*deleted_at IS NOT NULL.*" + match + ".*FOR UPDATE").WillReturnRows(
				sqlmock.NewRows([]string{"id", "user_id", "file_id", "source", "url", "storage_key", "size", "cover_url", "cover_file_id", "deleted_at", "created_at", "recycle_after", "media_purge_proof", "media_reviewed_at", "purpose"}).
					AddRow(a.Id, a.UserId, a.FileId, a.Source, a.Url, a.StorageKey, a.Size, a.CoverUrl, a.CoverFileId, deleted, a.CreatedAt, a.RecycleAfter, a.MediaPurgeProof, a.MediaReviewedAt, a.Purpose))
			m.ExpectQuery("SELECT .* FROM .storage_file. WHERE id IN .*FOR UPDATE").WillReturnRows(fileRows)
			m.ExpectQuery("SELECT .* FROM .storage_file_ref. WHERE owner_type='asset'").WillReturnRows(owned)
			m.ExpectQuery("SELECT .* FROM .storage_file_ref. WHERE asset_id IN .*requires_asset").WillReturnRows(sqlmock.NewRows([]string{"asset_id"}))
			for _, table := range []string{"work", "skill", "subject", "subject_version", "canvas", "canvas_version", "canvas_workflow", "canvas_timeline", "generation_task", "generation_batch_item", "compose_job", "media_job"} {
				m.ExpectQuery("SELECT .* FROM ." + table + ". WHERE").WillReturnRows(sqlmock.NewRows([]string{"id"}))
			}
			if name != "unverified cover" {
				m.ExpectQuery("SELECT .* FROM .storage_file. WHERE id = .*state = ").WillReturnRows(mediaFileRows(f, FileReady, 0))
				m.ExpectQuery("SELECT .* FROM .storage_file_ref. WHERE .*asset_id = .*OR file_id = .*OR url_hash = ").WillReturnRows(refs())
				n := 0
				if name == "favorite" {
					n = 1
				}
				m.ExpectQuery("SELECT count.* FROM .asset_favorite.").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(n))
			}
			if name != "favorite" && name != "unverified cover" {
				m.ExpectQuery("SELECT count.* FROM .asset_grant.").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
				if a.IsAuxiliary() {
					raw := "{}"
					if name == "avatar" {
						raw = `{"avatar":"` + a.Url + `"}`
					}
					m.ExpectQuery("SELECT .* FROM .user. WHERE").WillReturnRows(sqlmock.NewRows([]string{"id", "setting"}).AddRow(a.UserId, raw))
				}
			}
			if mode == reviewMedia {
				m.ExpectQuery("SELECT EXISTS.*storage_file_ref.*owner_id=.*slot IN .*cover.*storage_file WHERE.*asset WHERE .*id<>.*import_from").WillReturnRows(sqlmock.NewRows([]string{"used"}).AddRow(name == "review shared"))
				if name == "review" {
					expectMediaFileUsage(m, name)
					m.ExpectExec("UPDATE asset SET media_reviewed_at=.*WHERE id=.*media_purge_proof IS NULL.*trash_30d").WithArgs(sqlmock.AnyArg(), a.Id).WillReturnResult(sqlmock.NewResult(0, 1))
					m.ExpectExec("UPDATE asset SET media_purge_proof=SHA2.*media_reviewed_at.*WHERE id=.*media_reviewed_at=.*media_purge_proof IS NULL").WithArgs(a.Id, sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 1))
				}
			} else if name != "favorite" && name != "unverified cover" && name != "avatar" {
				m.ExpectQuery("SELECT .* FROM .asset. WHERE .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(a.Id))
				m.ExpectExec("DELETE FROM .asset. WHERE .*deleted_at IS NOT NULL").WillReturnResult(sqlmock.NewResult(0, 1))
				m.ExpectQuery("SELECT .* FROM .asset. WHERE id IN").WillReturnRows(sqlmock.NewRows([]string{"id"}))
				m.ExpectExec("UPDATE .storage_file_ref. SET").WillReturnResult(sqlmock.NewResult(0, 1))
				m.ExpectExec("INSERT INTO .storage_change.").WillReturnResult(sqlmock.NewResult(1, 1))
				m.ExpectQuery("SELECT EXISTS.*storage_file_ref.*asset_grant").WillReturnRows(sqlmock.NewRows([]string{"used"}).AddRow(name == "shared"))
				if name != "shared" {
					expectMediaFileUsage(m, name)
				}
				if name == "exclusive" || name == "shared cover" || a.IsAuxiliary() {
					m.ExpectExec("UPDATE .storage_file. SET .*purge_media_id.*state.*object_identity").WillReturnResult(sqlmock.NewResult(0, 1))
				}
				if name == "shared cover" {
					m.ExpectQuery("SELECT EXISTS.*storage_file_ref.*asset_grant").WillReturnRows(sqlmock.NewRows([]string{"used"}).AddRow(true))
				}
			}
			if name == "exclusive" || name == "unverified cover" || name == "review" || name == "unused attachment" || name == "reviewed attachment" {
				m.ExpectCommit()
			} else {
				m.ExpectRollback()
			}
			out, err := purgeAssets(context.Background(), a.UserId, 0, []int{a.Id}, mode, func(StorageFile) bool { return true })
			switch name {
			case "review":
				if err != nil || len(out.PendingFileIDs) != 0 || len(out.Purged) != 0 {
					t.Fatal(out, err)
				}
			case "exclusive", "unused attachment", "reviewed attachment":
				if err != nil || len(out.PendingFileIDs) != 1 || out.PendingFileIDs[0] != f.Id {
					t.Fatal(out, err)
				}
			case "unverified cover":
				if err != nil || len(out.Unresolved) != 1 || len(out.PendingFileIDs) != 0 {
					t.Fatal(out, err)
				}
			case "error":
				if !errors.Is(err, ErrAssetCheckIncomplete) {
					t.Fatal(out, err)
				}
			default:
				if !errors.Is(err, errMediaReferenced) || out != nil {
					t.Fatal(out, err)
				}
			}
		})
	}
}

func TestPendingMediaRechecksOriginalID(t *testing.T) {
	for _, name := range []string{"exclusive", "recent", "legacy", "error"} {
		t.Run(name, func(t *testing.T) {
			db, m := trackingDB(t)
			old := DB
			DB = db
			t.Cleanup(func() { DB = old })
			a, f, _ := purgeFixture()
			m.ExpectBegin()
			m.ExpectQuery("SELECT .* FROM .storage_file. WHERE .*state=.*FOR UPDATE").WillReturnRows(mediaFileRows(f, FilePurgePending, a.Id))
			m.ExpectQuery("SELECT EXISTS.*storage_file_ref.*asset_id IN .*asset_grant.*import_from").WillReturnRows(sqlmock.NewRows([]string{"used"}).AddRow(false))
			expectMediaFileUsage(m, name)
			if name == "error" {
				m.ExpectRollback()
			} else {
				m.ExpectExec("UPDATE .storage_file. SET .*state.*object_identity").WillReturnResult(sqlmock.NewResult(0, 1))
				m.ExpectCommit()
			}
			called := false
			next, err := collectPendingFile(context.Background(), f.Id, func(_ context.Context, file StorageFile) error {
				called = true
				if file.PurgeMediaId != a.Id {
					t.Fatal("lost media id")
				}
				return nil
			})
			if (err != nil) != (name == "error") || called != (name == "exclusive") || (next == FilePurged) != called {
				t.Fatal(next, err, called)
			}
		})
	}
}
