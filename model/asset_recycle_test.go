package model

import (
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestInternalStorageBoundaries(t *testing.T) {
	for _, tc := range []struct {
		source, purpose, category string
		internal                  bool
	}{
		{"upload", "", "", false}, {"generated", "", "", false}, {"compose", "", "", false},
		{"import", "", "", false}, {"media", "", "", true}, {"media", "", "style", false},
		{"import", "project", "", true}, {"import", "project", "prop", false},
		{"media", "auxiliary", "", true}, {"import", "auxiliary", "", true},
	} {
		a := Asset{Source: tc.source, Purpose: tc.purpose, LibraryCategory: tc.category}
		if a.InternalStorage() != tc.internal {
			t.Fatalf("wrong quota policy for %+v", tc)
		}
	}
}

func recycleFixture() Asset {
	return Asset{Id: 7, UserId: 8, FileId: 3, Url: "/upload/img", StorageKey: "img", Source: AssetSourceMedia,
		Size: 9, CreatedAt: 100, RecycleAfter: 100 + MediaRetentionSeconds}
}

func TestRecycleRequiresExplicitDeadlineAndOrigin(t *testing.T) {
	a := recycleFixture()
	if !a.dueForRecycle(a.RecycleAfter, true) || a.dueForRecycle(a.RecycleAfter-1, true) {
		t.Fatal("wrong retention window")
	}
	for _, change := range []func(*Asset){
		func(x *Asset) { x.LibraryCategory = "prop" }, func(x *Asset) { x.ImportFrom = 1 },
		func(x *Asset) { x.Purpose = "project" }, func(x *Asset) { x.Purpose = "unknown" },
		func(x *Asset) { x.FileId = 0 }, func(x *Asset) { x.CreatedAt = 0 },
		func(x *Asset) { x.RecycleAfter = 0 }, func(x *Asset) { x.StorageKey = "" },
		func(x *Asset) { x.Source = "upload" }, func(x *Asset) { x.Source = "generated" },
		func(x *Asset) { x.Source = "compose" }, func(x *Asset) { x.Source = "import" },
	} {
		row := a
		change(&row)
		if row.dueForRecycle(a.RecycleAfter, true) {
			t.Fatalf("unsafe candidate %+v", row)
		}
	}
	a.Purpose = AssetPurposeAuxiliary
	if a.dueForRecycle(a.RecycleAfter, false) {
		t.Fatal("a canvas cannot retire attachments")
	}
}

func TestRecycleProofRequiresExclusiveVerifiedFile(t *testing.T) {
	for _, name := range []string{"orphan", "shared", "url", "favorite", "grant", "avatar", "bad setting", "unverified", "wrong identity", "missing owner", "read failed"} {
		t.Run(name, func(t *testing.T) {
			db, m := trackingDB(t)
			a := recycleFixture()
			hash := digest(a.Url)
			files := sqlmock.NewRows([]string{"id", "storage_key", "url_hash", "size", "checksum", "object_identity", "state", "provider"})
			if name != "unverified" {
				identity := digest("local\x00\x00\x00" + a.StorageKey)
				if name == "wrong identity" {
					identity = digest("other")
				}
				files.AddRow(a.FileId, a.StorageKey, hash, a.Size, digest("content"), identity, FileReady, "local")
			}
			m.ExpectQuery("SELECT .* FROM .storage_file. WHERE id = .*state = ").WithArgs(3, FileReady).WillReturnRows(files)
			if name != "unverified" {
				refs := sqlmock.NewRows([]string{"active", "owner_type", "owner_id", "slot", "file_id", "url_hash"})
				if name != "missing owner" {
					refs.AddRow(true, "asset", a.Id, "original", a.FileId, hash)
				}
				if name == "shared" {
					refs.AddRow(true, "skill_version", 2, "cover", a.FileId, hash)
				}
				if name == "url" {
					refs.AddRow(true, "canvas_version", 2, "media", 0, hash)
				}
				query := m.ExpectQuery("SELECT .* FROM .storage_file_ref. WHERE .*asset_id = .*OR file_id = .*OR url_hash = ")
				if name == "read failed" {
					query.WillReturnError(errors.New("offline"))
				} else {
					query.WillReturnRows(refs)
				}
				if name != "wrong identity" && name != "missing owner" && name != "shared" && name != "url" && name != "read failed" {
					count := func(match bool) *sqlmock.Rows {
						n := 0
						if match {
							n = 1
						}
						return sqlmock.NewRows([]string{"count"}).AddRow(n)
					}
					m.ExpectQuery("SELECT count.* FROM .asset_favorite.").WillReturnRows(count(name == "favorite"))
					if name != "favorite" {
						m.ExpectQuery("SELECT count.* FROM .asset_grant.").WillReturnRows(count(name == "grant"))
					}
					if name == "avatar" || name == "bad setting" {
						a.Purpose = AssetPurposeAuxiliary
						raw := `{"avatar":"/upload/img"}`
						if name == "bad setting" {
							raw = "{"
						}
						m.ExpectQuery("SELECT .* FROM .user.").WillReturnRows(sqlmock.NewRows([]string{"id", "setting"}).AddRow(a.UserId, raw))
					}
				}
			}
			ok, err := recycleProof(db, &a, a.RecycleAfter)
			if (err != nil) != (name == "read failed") || ok != (name == "orphan") {
				t.Fatalf("proof=%v error=%v", ok, err)
			}
			if err := m.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCollectionChecksNewBytesUnderLock(t *testing.T) {
	db, m := trackingDB(t)
	m.ExpectQuery("SELECT .* FROM .asset. WHERE .*FOR UPDATE").WithArgs(7, 8, 0).
		WillReturnRows(sqlmock.NewRows([]string{"id", "source", "type", "url", "size"}).AddRow(7, "media", "image", "/upload/img", 123))
	full := errors.New("full")
	err := SetLibraryCategoryTx(db, 8, 0, 7, "", "prop", func(n int64) error {
		if n != 123 {
			t.Fatalf("wrong bytes %d", n)
		}
		return full
	})
	if !errors.Is(err, full) {
		t.Fatal(err)
	}
	if err := m.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestStyleReferenceUploadsAreRetained(t *testing.T) {
	p := storageProjection{RefUrls: `["/upload/img"]`}
	b, partial := p.bindings("style")
	if partial || len(b) != 1 || b["reference."+digest("/upload/img")].URLHash != digest("/upload/img") {
		t.Fatal(b)
	}
}
