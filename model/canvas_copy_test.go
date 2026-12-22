package model

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestCopySharedGraphRequiresIndependentMedia(t *testing.T) {
	raw := `{"nodes":[{"id":"n","selected":true,"data":{"prompt":"my text","taskId":7,"subject_ids":[11],"assetId":13,"content":"/upload/ok.jpg","refItems":[{"asset_id":42,"url":"/upload/foreign.jpg"}],"otherAssetIds":[13,42],"refUrls":["/upload/ok.jpg","/upload/foreign.jpg"]}}]}`
	result, err := materializeSharedGraph(raw, map[int]int{13: 57}, map[string]bool{"/upload/ok.jpg": true})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"selected", "taskId", "subject_ids", "13", "42", "foreign.jpg"} {
		if strings.Contains(result, key) {
			t.Fatalf("private reference %q copied: %s", key, result)
		}
	}
	for _, key := range []string{`"assetId":57`, `"requiresMediaSelection":true`, `"otherAssetIds":[57]`, "/upload/ok.jpg", "my text"} {
		if !strings.Contains(result, key) {
			t.Fatalf("missing %q: %s", key, result)
		}
	}
	sanitized, err := materializeSharedGraph(SanitizeSharedGraph(raw), nil, nil)
	if err != nil || !json.Valid([]byte(sanitized)) || strings.Contains(sanitized, ".jpg") || !strings.Contains(sanitized, "requiresMediaSelection") {
		t.Fatalf("retained preview URL in copy: %s, %v", sanitized, err)
	}
}

func TestCopySharedPublishedMediaChecksExactSnapshot(t *testing.T) {
	for _, current := range []bool{true, false} {
		db, m := trackingDB(t)
		const raw = `{"nodes":[{"id":"n","data":{"kind":"image","content":"/upload/ok.jpg"}}]}`
		const stale = `{"nodes":[]}`
		data := raw
		if !current {
			data = stale
		}
		m.ExpectQuery("SELECT .* FROM .work. .*status=.*open_source=1.*FOR UPDATE").WithArgs(7, 23, WorkStatusPublished, 5).
			WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "source_canvas_id", "snapshot_id"}).AddRow(7, 23, 5, 9))
		m.ExpectQuery("SELECT .* FROM .work_version.").WithArgs(9, 7, 23).
			WillReturnRows(sqlmock.NewRows([]string{"id", "work_id", "user_id", "source_canvas_id", "data"}).AddRow(9, 7, 23, 5, data))
		if current {
			m.ExpectQuery("SELECT asset.* JOIN storage_file_ref r .*JOIN storage_file f .*team_id=0.*FOR UPDATE").
				WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "file_id", "url", "source"}).AddRow(2, 23, 990, "/upload/ok.jpg", "generated"))
		}
		out, err := copySharedMedia(db, 23, &Canvas{Id: 5, UserId: 23, Graph: raw}, 7)
		if current && (err != nil || !strings.Contains(out, "/upload/ok.jpg")) {
			t.Fatalf("lost authorized template: %q %v", out, err)
		}
		if !current && !errors.Is(err, ErrNotFound) {
			t.Fatalf("stale snapshot reused: %v", err)
		}
	}
}
