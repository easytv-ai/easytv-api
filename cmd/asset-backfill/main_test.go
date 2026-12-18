package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"easytv-api/model"
	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func example() (model.Asset, model.StorageFile, mapping) {
	a := model.Asset{Id: 8, UserId: 3, CreatedAt: 17, StorageKey: "obj", Source: "upload", Url: "/sample", Size: 100}
	f := model.StorageFile{Id: 4, Provider: "p", Instance: "i", Bucket: "b", StorageKey: a.StorageKey, URLHash: hash(a.Url), ObjectIdentity: hash("p\x00i\x00b\x00obj"), Checksum: hash("content"), State: "ready", Size: a.Size}
	return a, f, mapping{AssetID: a.Id, UserID: a.UserId, Fingerprint: fingerprint(&a), FileID: f.Id, Identity: f.ObjectIdentity, Checksum: f.Checksum, Authorization: "verified_owner", Version: "unversioned"}
}

func testManifest() *manifest {
	_, _, v := example()
	return &manifest{Schema: "asset-backfill/v1", Target: hash("scope"), Through: 8, Expires: time.Now().Unix() + 60, Items: []mapping{v}}
}

func TestVerifyBeforeUse(t *testing.T) {
	m := testManifest()
	raw, _ := json.Marshal(m)
	o, err := parseOptions([]string{"-through-id", "8", "-manifest", "input", "-manifest-sha256", hash(string(raw))})
	if err != nil || o.apply {
		t.Fatal("expected dry run")
	}
	if _, err = verified(bytes.NewReader(raw), o, m.Expires-1); err != nil {
		t.Fatal(err)
	}
	if _, err = verified(bytes.NewReader(raw), o, m.Expires); err == nil {
		t.Fatal("expired approval")
	}
	if _, err = verified(bytes.NewReader(append(raw, ' ')), o, m.Expires-1); err == nil {
		t.Fatal("changed file")
	}
	for _, bad := range []string{
		strings.Replace(string(raw), `"team_id":0,`, "", 1),
		strings.Replace(string(raw), `"team_id":0`, `"team_id":1,"team_id":0`, 1),
		strings.Replace(string(raw), "verified_owner", "revoked", 1),
		strings.Replace(string(raw), "unversioned", "latest", 1),
		strings.Replace(string(raw), `"through_id":8`, `"through_id":7`, 1),
	} {
		o.checksum = hash(bad)
		if _, err = verified(strings.NewReader(bad), o, m.Expires-1); err == nil {
			t.Fatal("unsafe approval")
		}
	}
}

func TestSourceAndObjectIdentity(t *testing.T) {
	a, f, v := example()
	if !eligible(&a, v) || !matches(&a, &f, v) {
		t.Fatal("fixture")
	}
	for _, change := range []func(*model.Asset){
		func(x *model.Asset) { x.DeletedAt.Valid = true }, func(x *model.Asset) { x.Name = "changed" }, func(x *model.Asset) { x.TeamId = 7 }, func(x *model.Asset) { x.ImportFrom = 4 }, func(x *model.Asset) { x.UserId++ },
	} {
		x := a
		change(&x)
		if eligible(&x, v) {
			t.Fatal("changed or ineligible asset")
		}
	}
	for _, change := range []func(*model.StorageFile){
		func(x *model.StorageFile) { x.Bucket = "other" }, func(x *model.StorageFile) { x.State = "unverified" }, func(x *model.StorageFile) { x.URLHash = "" }, func(x *model.StorageFile) { x.Checksum = "" }, func(x *model.StorageFile) { x.Size++ },
	} {
		x := f
		change(&x)
		if matches(&a, &x, v) {
			t.Fatal("wrong file")
		}
	}
}

func mockDB(t *testing.T) (*gorm.DB, sqlmock.Sqlmock) {
	t.Helper()
	conn, m, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := m.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
		conn.Close()
	})
	db, err := gorm.Open(mysql.New(mysql.Config{Conn: conn, SkipInitializeWithVersion: true}), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	if err := model.RegisterStorageTracking(db); err != nil {
		t.Fatal(err)
	}
	return db, m
}

func assetRows(file int) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"id", "user_id", "created_at", "storage_key", "source", "url", "size", "file_id"}).AddRow(8, 3, 17, "obj", "upload", "/sample", 100, file)
}

func refs(file int) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"id", "slot", "url_hash", "active", "file_id"}).AddRow(5, "original", hash("/sample"), true, file)
}

func expectReads(m sqlmock.Sqlmock, apply bool, file, revision int) {
	_, f, _ := example()
	suffix := ""
	if apply {
		suffix = ".*FOR UPDATE"
	}
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .asset. WHERE .*team_id.*deleted_at" + suffix).WillReturnRows(assetRows(file))
	m.ExpectQuery("SELECT .* FROM .user." + suffix).WillReturnRows(sqlmock.NewRows([]string{"id", "status"}).AddRow(3, 1))
	m.ExpectQuery("SELECT .* FROM .asset_grant." + suffix).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	m.ExpectQuery("SELECT .* FROM .storage_file. WHERE url_hash" + suffix).WillReturnRows(sqlmock.NewRows([]string{"id", "provider", "instance", "bucket", "storage_key", "object_identity", "url_hash", "checksum", "state", "size"}).AddRow(f.Id, f.Provider, f.Instance, f.Bucket, f.StorageKey, f.ObjectIdentity, f.URLHash, f.Checksum, f.State, f.Size))
	m.ExpectQuery("SELECT .* FROM .asset. WHERE file_id" + suffix).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	m.ExpectQuery("SELECT .* FROM .storage_file_ref." + suffix).WillReturnRows(refs(file))
	if file == 0 {
		m.ExpectQuery("SELECT .* FROM .storage_change." + suffix).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(revision))
	}
}

func TestDryRunReplayAndRevisionConflict(t *testing.T) {
	db, m := mockDB(t)
	plan := testManifest()
	for _, tc := range []struct {
		apply          bool
		file, revision int
		want           string
	}{{false, 0, 0, "would_bind"}, {true, 4, 0, "already_bound"}, {true, 0, 12, "revision_changed"}} {
		expectReads(m, tc.apply, tc.file, tc.revision)
		m.ExpectCommit()
		var out bytes.Buffer
		if err := process(db, options{apply: tc.apply, batch: 1}, plan, &out); err != nil || !strings.Contains(out.String(), tc.want) {
			t.Fatalf("%v %s", err, out.String())
		}
	}
	if err := process(db, options{after: 8, batch: 1}, plan, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
}

func TestTrackedWriteAndRollback(t *testing.T) {
	db, m := mockDB(t)
	for _, commit := range []bool{true, false} {
		expectReads(m, true, 0, 0)
		m.ExpectExec("UPDATE .storage_file_ref. SET .*file_id").WillReturnResult(sqlmock.NewResult(0, 1))
		m.ExpectQuery("SELECT .* FROM .asset. .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(8))
		m.ExpectExec("UPDATE .asset. SET .*file_id").WillReturnResult(sqlmock.NewResult(0, 1))
		m.ExpectQuery("SELECT .* FROM .asset. WHERE id IN").WillReturnRows(assetRows(4))
		m.ExpectQuery("SELECT .* FROM .storage_file_ref.").WillReturnRows(refs(4))
		if commit {
			m.ExpectExec("INSERT INTO .storage_change.").WillReturnResult(sqlmock.NewResult(7, 1))
			m.ExpectQuery("SELECT .* FROM .asset. .*FOR UPDATE").WillReturnRows(assetRows(4))
			m.ExpectQuery("SELECT .* FROM .storage_file_ref. .*FOR UPDATE").WillReturnRows(refs(4))
			m.ExpectQuery("SELECT .* FROM .storage_change. .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(7))
			m.ExpectCommit()
		} else {
			m.ExpectExec("INSERT INTO .storage_change.").WillReturnError(changed)
			m.ExpectRollback()
		}
		var out bytes.Buffer
		err := process(db, options{apply: true, batch: 1}, testManifest(), &out)
		if (err == nil) != commit || strings.Contains(out.String(), "next_after_id") != commit {
			t.Fatalf("commit %t: %v %s", commit, err, out.String())
		}
	}
}
