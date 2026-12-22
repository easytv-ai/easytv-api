package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"

	"easytv-api/model"
)

type purgeTransport func(*http.Request) (*http.Response, error)

func (fn purgeTransport) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

func testPurgeDigest(s string) string {
	hash := sha256.Sum256([]byte(s))
	return hex.EncodeToString(hash[:])
}

func TestPurgeOSSNeedsVerifiedObjectAndScope(t *testing.T) {
	t.Setenv("ASSET_PURGE_DISABLED", "false")
	const key = "2026/12/18/sample.bin"
	const data = "immutable"
	store := &OSSStorage{Bucket: "bucket", Endpoint: "storage.invalid", Prefix: "app", BaseUrl: "https://cdn.invalid", KeyId: "test", KeySecret: "test"}
	f := model.StorageFile{Provider: "oss", Instance: store.Endpoint, Bucket: store.Bucket, StorageKey: store.objectKey(key), State: model.FilePurgePending, Size: int64(len(data)), Checksum: testPurgeDigest(data)}
	f.URLHash = testPurgeDigest(store.BaseUrl + "/" + f.StorageKey)
	if k, ok := purgeDestination(store, f); !ok || k != key {
		t.Fatal("valid destination rejected")
	}
	for _, bad := range []string{"other/file", "app/../test", "app/file?versionId=1", "app/%2Fother", "app//bad"} {
		copy := f
		copy.StorageKey = bad
		copy.URLHash = testPurgeDigest(store.BaseUrl + "/" + bad)
		if _, ok := purgeDestination(store, copy); ok {
			t.Fatalf("unsafe destination: %s", bad)
		}
	}
	changed := f
	changed.Bucket = "another"
	if _, ok := purgeDestination(store, changed); ok {
		t.Fatal("bucket changed")
	}
	for _, tc := range []struct {
		name, body, version string
		deleted             bool
	}{
		{"ok", data, "", true}, {"checksum", "overwrote", "", false}, {"versioned", data, "v1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			store.client = &http.Client{Transport: purgeTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host != "bucket.storage.invalid" || req.URL.Path != "/"+f.StorageKey {
					t.Fatal(req.URL)
				}
				h := http.Header{}
				h.Set("ETag", `"etag"`)
				h.Set("x-oss-version-id", tc.version)
				if req.Method == http.MethodGet {
					return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(tc.body)), ContentLength: int64(len(tc.body))}, nil
				}
				if req.Method != http.MethodDelete || req.Header.Get("If-Match") != h.Get("ETag") {
					t.Fatal(req.Method)
				}
				called = true
				return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
			})}
			err := store.removeVerified(context.Background(), f, key)
			if called != tc.deleted || (err == nil) != tc.deleted {
				t.Fatalf("delete=%v err=%v", called, err)
			}
		})
	}
}

func TestPurgeReadsDistinguishNetworkFromChangedContent(t *testing.T) {
	f := model.StorageFile{Size: 4, Checksum: testPurgeDigest("test")}
	ctx := context.Background()
	if err := verifyPurgeContent(ctx, iotest.ErrReader(io.ErrUnexpectedEOF), f); !errors.Is(err, model.CheckRead) {
		t.Fatalf("read failed but file was reported as changed: %v", err)
	}
	if err := verifyPurgeContent(ctx, strings.NewReader("abcd"), f); !errors.Is(err, model.CheckChanged) {
		t.Fatalf("mismatched checksum became retryable: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := verifyPurgeContent(canceled, strings.NewReader("test"), f); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation lost: %v", err)
	}
	t.Setenv("ASSET_PURGE_DISABLED", "true")
	if err := removeVerifiedFile(ctx, f); !errors.Is(err, model.ErrPurgePaused) {
		t.Fatalf("disabled deletion must not consume an object: %v", err)
	}
}
