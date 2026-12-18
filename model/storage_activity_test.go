package model

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"strings"
	"testing"

	"easytv-api/common"
	"github.com/DATA-DOG/go-sqlmock"
)

func TestStorageActivityCountsOnlyPhysicalDeletes(t *testing.T) {
	db, m := trackingDB(t)
	old := DB
	DB = db
	t.Cleanup(func() { DB = old })
	m.ExpectBegin()
	m.ExpectQuery("SELECT status, COUNT.*SUM.*status='purged',size,0.*FROM storage_file f WHERE .*UNION ALL.*FROM asset a LEFT JOIN storage_file.*WHERE .*asset_id=.* OR file_id=.*AND user_id=.*GROUP BY").
		WithArgs(2592000, 41, 41, 7).
		WillReturnRows(sqlmock.NewRows([]string{"status", "records", "released"}).
			AddRow("purged", 2, 5368709120).AddRow("purge_pending", 3, 0).AddRow("unverified", 13, 0).AddRow("protected", 5, 0))
	m.ExpectQuery("SELECT .*FROM storage_file f WHERE .*UNION ALL.*WHERE .*asset_id=.* OR file_id=.*AND user_id=.*AND status=.*ORDER BY occurred_at DESC,status,asset_id DESC,file_id DESC LIMIT 10 OFFSET 10").
		WithArgs(2592000, 41, 41, 7, "unverified").
		WillReturnRows(sqlmock.NewRows([]string{"status", "reason", "asset_id", "file_id", "user_id", "size", "occurred_at"}).AddRow("unverified", "file_conflict", 41, 9, 7, 555, 300))
	m.ExpectCommit()
	report, err := StorageActivity(context.Background(), &common.PageInfo{Page: 2, PageSize: 10}, "unverified", 41, 7)
	if err != nil || report.Total != 13 || report.Counts["purged"] != 2 || report.ReleasedBytes != 5368709120 || len(report.Items) != 1 || !report.Items[0].Retryable || report.Items[0].Reason != "file_conflict" {
		t.Fatalf("%+v %v", report, err)
	}
	body, _ := json.Marshal(report)
	for _, field := range []string{"storage_key", "url_hash", "checksum", "object_identity", "historical_stamp", "bucket", "instance"} {
		if strings.Contains(string(body), field) {
			t.Fatal("sensitive metadata in response", field)
		}
	}
}

func TestStorageActivityNoResultsOrInvalidFilter(t *testing.T) {
	db, m := trackingDB(t)
	old := DB
	DB = db
	t.Cleanup(func() { DB = old })
	for _, status := range []string{"bad", "unknown"} {
		if _, err := StorageActivity(context.Background(), nil, status, 0, 0); err == nil {
			t.Fatal("unexpected state accepted")
		}
	}
	m.ExpectBegin()
	m.ExpectQuery("SELECT status, COUNT.*GROUP BY").WithArgs(2592000).WillReturnRows(sqlmock.NewRows([]string{"status", "records", "released"}))
	m.ExpectCommit()
	r, err := StorageActivity(context.Background(), nil, "", 0, 0)
	if err != nil || r.Total != 0 || len(r.Counts) != len(activityStates) || r.Items == nil {
		t.Fatal(r, err)
	}
}

func TestStorageActivityReasonsDoNotPersistRawErrors(t *testing.T) {
	for err, want := range map[error]string{CheckPath: "invalid_path", CheckCover: "invalid_cover", CheckConflict: "file_conflict", errMediaReferenced: "referenced", context.DeadlineExceeded: "timeout", fs.ErrNotExist: "object_missing", errors.New("private path or signed URL"): "read_failed"} {
		if code := storageReason(err, "read_failed"); code != want {
			t.Fatal(code)
		}
	}
}
