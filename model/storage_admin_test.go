package model

import (
	"context"
	"testing"

	"easytv-api/common"
	"github.com/DATA-DOG/go-sqlmock"
)

func TestAdminStorageOverview(t *testing.T) {
	db, m := trackingDB(t)
	old := DB
	DB = db
	t.Cleanup(func() { DB = old })
	ctx := context.Background()
	for _, args := range [][3]int{{91, 0, 0}, {7, -1, 0}, {30, 8, 8}} {
		if _, err := StorageOverview(ctx, args[0], args[1], args[2]); err == nil {
			t.Fatal("invalid query accepted", args)
		}
	}
	m.ExpectBegin()
	m.ExpectQuery("SELECT f.state, .*FROM storage_file f LEFT JOIN .*GROUP BY file_id.*SELECT DISTINCT file_id FROM storage_file_ref.*WHERE f.state<>'purged'").WillReturnRows(
		sqlmock.NewRows([]string{"state", "kind", "src", "files", "bytes", "library_bytes", "protected_bytes"}).
			AddRow(FileReady, "video", "generated", 2, 5368709120, 256, 512).
			AddRow(FilePurgePending, "other", "other", 1, 300, 0, 0).
			AddRow(FilePurgeHold, "video", "upload", 1, 44, 0, 0).
			AddRow(FileUnverified, "other", "other", 4, 800, 0, 0).
			AddRow(FileUploading, "other", "other", 1, 0, 0, 0))
	m.ExpectQuery("SELECT .*DIV 86400 AS bucket.*updated_at>=.*state='purged'").WillReturnRows(
		sqlmock.NewRows([]string{"bucket", "added", "released"}).AddRow(6, 500, 47))
	m.ExpectQuery("SELECT COUNT.*FROM .*storage_file.*WHERE .*id IN .*SELECT .*file_id.*user_id = .*team_id = 0.*id IN .*SELECT .*cover_file_id.*user_id = .*team_id = 0").
		WithArgs("ready", 7, 7).
		WillReturnRows(sqlmock.NewRows([]string{"files", "bytes"}).AddRow(2, 75))
	m.ExpectCommit()
	out, err := StorageOverview(ctx, 7, 7, 0)
	if err != nil || out.Files != 4 || out.Bytes != 5368709464 || out.Held != 1 || out.Unverified != 5 || out.PendingBytes != 300 ||
		out.ByType["video"] != 5368709164 || out.BySource["generated"] != 5368709120 || out.LibraryBytes != 256 || out.ProtectedBytes != 512 ||
		len(out.Days) != 7 || out.Days[0].Day == "" || out.Days[6].Released != 47 || out.Scope == nil || out.Scope.UserID != 7 || out.Scope.Bytes != 75 {
		t.Fatalf("report=%+v error=%v", out, err)
	}
}

func TestAdminStorageRefs(t *testing.T) {
	db, m := trackingDB(t)
	old := DB
	DB = db
	t.Cleanup(func() { DB = old })
	m.ExpectQuery("SELECT asset.id AS asset_id.*active=1 AND .*generation_task.*WHERE asset.id IN").WithArgs(57, 58).
		WillReturnRows(sqlmock.NewRows([]string{"asset_id", "ref_count", "file_state"}).AddRow(57, 2, FileReady).AddRow(58, 0, FileUnverified))
	usage, err := AdminAssetRetention(context.Background(), []*Asset{{Id: 57}, {Id: 58}})
	if err != nil || usage[57].RefCount != 2 || usage[58].FileState != FileUnverified {
		t.Fatal(usage, err)
	}
	m.ExpectBegin()
	m.ExpectQuery("SELECT .*FROM .*asset.*WHERE .*id.*LIMIT 1").WithArgs(57).WillReturnRows(
		sqlmock.NewRows([]string{"id", "file_id", "cover_file_id"}).AddRow(57, 84, 0))
	m.ExpectQuery("SELECT count.*FROM .*storage_file_ref.*active=1 .*NOT .*owner_type='asset'.*asset_id=.* OR file_id IN").
		WithArgs(57, 57, 84).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	m.ExpectQuery("SELECT owner_type,owner_id,file_id,requires_asset,updated_at .*ORDER BY .* LIMIT 10").
		WithArgs(57, 57, 84).WillReturnRows(sqlmock.NewRows([]string{"owner_type", "owner_id", "file_id", "requires_asset", "updated_at"}).AddRow("canvas", 1, 84, true, 100))
	m.ExpectCommit()
	rows, total, err := StorageAssetRefs(context.Background(), 57, &common.PageInfo{Page: 1, PageSize: 10})
	if err != nil || total != 1 || len(rows) != 1 || rows[0].OwnerID != 1 || rows[0].OwnerType != "canvas" || !rows[0].RequiresAsset {
		t.Fatal(rows, total, err)
	}
}
