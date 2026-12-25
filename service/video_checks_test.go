package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"easytv-api/model"
	"github.com/DATA-DOG/go-sqlmock"
)

func TestVideoCheckLeaseAndVersion(t *testing.T) {
	for _, tc := range []struct {
		name   string
		claim  int64
		status int
	}{
		{"success", 1, 200}, {"already_claimed", 0, 200}, {"replaced", 1, 412},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("WORKER_TAG", "test-video")
			m := reservationDB(t, true)
			store, u := multipartFixture()
			const content = "movie bytes"
			f, err := storageTarget(store, u.StorageKey)
			if err != nil {
				t.Fatal(err)
			}
			var reads int
			store.client = &http.Client{Transport: directTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/"+f.StorageKey || r.Method != "GET" || r.Header.Get("If-Match") != "\"fixed\"" {
					t.Fatal("unconditional video read")
				}
				reads++
				return &http.Response{StatusCode: tc.status, Header: http.Header{"Etag": {`"fixed"`}}, ContentLength: int64(len(content)), Body: io.NopCloser(strings.NewReader(content))}, nil
			})}
			m.ExpectQuery("SELECT .* FROM .storage_file. WHERE video_check_at <= .*video_check_tag = .*").
				WithArgs(sqlmock.AnyArg(), "test-video", model.FileReady, "oss", store.Endpoint, store.Bucket).
				WillReturnRows(sqlmock.NewRows([]string{"id", "storage_key", "object_identity", "video_check_at", "video_etag", "size"}).AddRow(42, f.StorageKey, f.ObjectIdentity, 77, "fixed", len(content)))
			m.ExpectBegin()
			m.ExpectExec("UPDATE .storage_file. SET .*video_check_at.* WHERE .*video_check_at.*video_etag.*checksum = ''").
				WillReturnResult(sqlmock.NewResult(0, tc.claim))
			m.ExpectCommit()
			if tc.claim == 1 && tc.status == 200 {
				m.ExpectBegin()
				m.ExpectExec("UPDATE .storage_file. SET .checksum.=.*video_check_at.*video_etag.* WHERE .*video_check_at.*video_etag").
					WithArgs(uploadDigest(content), nil, nil, nil, sqlmock.AnyArg(), 42, sqlmock.AnyArg(), "fixed", model.FileReady).
					WillReturnResult(sqlmock.NewResult(0, 1))
				m.ExpectCommit()
			}
			err = checkNextVideo(context.Background(), model.DB, store)
			if (err != nil) != (tc.status == 412) || int64(reads) != tc.claim {
				t.Fatalf("reads=%d error=%v", reads, err)
			}
		})
	}
}

func TestVideoCheckPendingPlayback(t *testing.T) {
	t.Setenv("WORKER_TAG", "")
	store, u := multipartFixture()
	var version = "fixed"
	store.client = &http.Client{Transport: directTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != "HEAD" {
			t.Fatal("playback must not download source")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Etag": {version}}, ContentLength: u.Bytes, Body: http.NoBody}, nil
	})}
	f := &model.StorageFile{VideoETag: "fixed", Size: u.Bytes, VideoCheckAt: time.Now().Unix()}
	if !pendingVideoMatches(store, u.StorageKey, f) {
		t.Fatal("same object should be available")
	}
	version = "changed"
	if pendingVideoMatches(store, u.StorageKey, f) {
		t.Fatal("changed object accepted")
	}
	version = "fixed"
	f.VideoCheckAt = 0
	if pendingVideoMatches(store, u.StorageKey, f) {
		t.Fatal("missing checksum without pending job accepted")
	}
}
