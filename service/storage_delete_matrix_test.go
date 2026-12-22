package service

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"easytv-api/model"
)

func TestDeleteMatrixCommittedQueueSwitches(t *testing.T) {
	for _, tc := range []struct {
		name, tag, pause, pauseAuto string
		tracked, available          bool
	}{
		{"enabled", "", "false", "false", true, true},
		{"automatic_only_paused", "", "false", "true", true, true},
		{"all_paused", "", "true", "false", true, false},
		{"development", "local", "false", "false", true, false},
		{"missing_tracking", "", "false", "false", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reservationDB(t, tc.tracked)
			t.Setenv("WORKER_TAG", tc.tag)
			t.Setenv("ASSET_PURGE_DISABLED", tc.pause)
			t.Setenv("ASSET_AUTO_PURGE_DISABLED", tc.pauseAuto)
			if got := QueueConsumerAvailable(); got != tc.available {
				t.Fatalf("queue consumer available=%v, want %v", got, tc.available)
			}
		})
	}
}

func TestDeleteMatrixConfirmedBatchPause(t *testing.T) {
	t.Setenv("ASSET_PURGE_DISABLED", "false")
	t.Setenv("ASSET_AUTO_PURGE_DISABLED", "true")
	ids := make([]int, model.FilePurgeBatchSize+1)
	for i := range ids {
		ids[i] = i + 1
	}
	calls := 0
	collectConfirmedFiles(context.Background(), ids, func(_ context.Context, _ func(context.Context, model.StorageFile) error, batch []int) (int, int, error) {
		calls++
		if calls != 1 || len(batch) != model.FilePurgeBatchSize {
			t.Fatal("processed a second batch after pause")
		}
		t.Setenv("ASSET_PURGE_DISABLED", "true")
		return len(batch), 0, nil
	})
	if calls != 1 {
		t.Fatal("pausing automatic expiry blocked a committed batch")
	}
}

// 限定在每个用例自己创建的空临时目录，核对实际文件及同目录其他文件。
func TestDeleteMatrixVerifiedLocalFile(t *testing.T) {
	const key, data = "matrix-sample.bin", "sample content"
	for _, tc := range []struct {
		name string
		want error
	}{
		{"verified", nil},
		{"checksum", model.CheckChanged},
		{"size", model.CheckChanged},
		{"historical_generation", model.CheckChanged},
		{"missing", fs.ErrNotExist},
		{"canceled", context.Canceled},
		{"paused", model.ErrPurgePaused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ASSET_AUTO_PURGE_DISABLED", "true")
			t.Setenv("ASSET_PURGE_DISABLED", "false")
			root := t.TempDir()
			target, neighbor := filepath.Join(root, key), filepath.Join(root, "keep.bin")
			if err := os.WriteFile(neighbor, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			f := model.NewStorageFile("local", root, "", key)
			f.State = model.FilePurgePending
			f.Size = int64(len(data))
			f.Checksum = testPurgeDigest(data)
			if tc.name != "missing" {
				if err := os.WriteFile(target, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(target)
				if err != nil {
					t.Fatal(err)
				}
				stamp := info.ModTime()
				if tc.name == "historical_generation" {
					stamp = stamp.Add(-time.Hour)
				}
				f.HistoricalStamp = historicalStamp(stamp, "")
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch tc.name {
			case "checksum":
				f.Checksum = testPurgeDigest("other content!")
			case "size":
				f.Size++
			case "canceled":
				cancel()
			case "paused":
				t.Setenv("ASSET_PURGE_DISABLED", "true")
			}
			if err := removeVerifiedLocal(ctx, f, key); !errors.Is(err, tc.want) {
				t.Fatalf("remove: %v, want %v", err, tc.want)
			}
			if got, err := os.ReadFile(neighbor); err != nil || string(got) != data {
				t.Fatalf("neighbor changed: %v", err)
			}
			got, err := os.ReadFile(target)
			if tc.want == nil || tc.name == "missing" {
				if !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("target should be absent: %v", err)
				}
			} else if err != nil || string(got) != data {
				t.Fatalf("protected file changed: %v", err)
			}
		})
	}
}

// 所有请求由内存 transport 应答。网络、真实存储和配置均不参与。
func TestDeleteMatrixOSSFailures(t *testing.T) {
	const key, data, etag = "matrix-sample.bin", "sample content", "\"exact\""
	for _, tc := range []struct {
		name                    string
		getStatus, deleteStatus int
		want                    error
	}{
		{"missing", 404, 0, model.CheckMissing},
		{"upstream_error", 503, 0, model.CheckRead},
		{"redirect", 302, 0, model.CheckRead},
		{"weak_etag", 200, 0, model.CheckChanged},
		{"no_etag", 200, 0, model.CheckChanged},
		{"bad_length", 200, 0, model.CheckChanged},
		{"pause_during_read", 200, 0, model.ErrPurgePaused},
		{"conditional_delete_failed", 200, 412, nil},
		{"delete_marker", 200, 204, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ASSET_PURGE_DISABLED", "false")
			s := &OSSStorage{Bucket: "bucket", Endpoint: "storage.invalid", BaseUrl: "https://cdn.invalid", KeyId: "test", KeySecret: "test"}
			f := model.NewStorageFile("oss", s.Endpoint, s.Bucket, key)
			f.State = model.FilePurgePending
			f.Size = int64(len(data))
			f.Checksum = testPurgeDigest(data)
			reads, deletes := 0, 0
			s.client = &http.Client{Transport: purgeTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host != "bucket.storage.invalid" || req.URL.Path != "/"+key {
					t.Fatalf("unexpected destination: %v", req.URL)
				}
				h := http.Header{}
				if req.Method == http.MethodGet {
					reads++
					h.Set("ETag", etag)
					size := f.Size
					switch tc.name {
					case "weak_etag":
						h.Set("ETag", "W/"+etag)
					case "no_etag":
						h.Del("ETag")
					case "bad_length":
						size++
					case "pause_during_read":
						t.Setenv("ASSET_PURGE_DISABLED", "true")
					case "redirect":
						h.Set("Location", "https://other.invalid/")
					}
					return &http.Response{StatusCode: tc.getStatus, Header: h, Body: io.NopCloser(strings.NewReader(data)), ContentLength: size}, nil
				}
				if req.Method != http.MethodDelete || tc.deleteStatus == 0 || req.Header.Get("If-Match") != etag {
					t.Fatalf("unexpected %s or missing conditional header", req.Method)
				}
				deletes++
				if tc.name == "delete_marker" {
					h.Set("x-oss-delete-marker", "true")
				}
				return &http.Response{StatusCode: tc.deleteStatus, Header: h, Body: http.NoBody}, nil
			})}
			err := s.removeVerified(context.Background(), f, key)
			wantDeletes := 0
			if tc.deleteStatus != 0 {
				wantDeletes = 1
			}
			if reads != 1 || deletes != wantDeletes || err == nil || tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("reads=%d deletes=%d err=%v", reads, deletes, err)
			}
		})
	}
}
