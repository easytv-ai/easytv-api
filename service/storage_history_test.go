package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"easytv-api/model"
)

func historicalFixture() (model.Asset, time.Time) {
	at := time.Date(2026, 1, 12, 12, 0, 0, 0, time.Local)
	key := fmt.Sprintf("%s/%dabc123.mp4", at.Format("2006/01/02"), at.UnixMilli())
	return model.Asset{StorageKey: key, Url: "/upload/" + key, Type: model.AssetTypeVideo, Size: 5, CreatedAt: at.Unix() + 2}, at
}

func TestHistoricalLocalProbe(t *testing.T) {
	a, at := historicalFixture()
	store := &LocalStorage{Dir: t.TempDir()}
	write := func(key, data string, when time.Time) {
		t.Helper()
		p := filepath.Join(store.Dir, filepath.FromSlash(key))
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, when, when); err != nil {
			t.Fatal(err)
		}
	}
	write(a.StorageKey, "movie", at)
	cover := strings.TrimSuffix(a.StorageKey, ".mp4") + "_cover.jpg"
	a.CoverUrl = "/upload/" + cover
	probe := func(a model.Asset) []model.StorageFile {
		files, _ := probeHistoricalAsset(context.Background(), store, a)
		return files
	}
	if probe(a) != nil {
		t.Fatal("accepted missing cover")
	}
	write(cover, "bad image", at)
	if probe(a) != nil {
		t.Fatal("accepted invalid cover")
	}
	write(cover, "\xff\xd8\xff\xe0test", at.Add(10*time.Second))
	files := probe(a)
	if len(files) != 2 || files[0].Checksum != testPurgeDigest("movie") || files[1].StorageKey != cover || !sameHistoricalObject(files[0], at, "") {
		t.Fatalf("unexpected evidence %+v", files)
	}
	if !confirmHistoricalFile(context.Background(), store, files[0]) {
		t.Fatal("matching file rejected")
	}
	// 普通上传可能没有历史版本戳。管理员重试仍需核对真实字节。
	upload := files[0]
	upload.HistoricalStamp = ""
	if err := verifyCurrentObject(context.Background(), store, a.StorageKey, upload); err != nil {
		t.Fatal(err)
	}
	write(a.StorageKey, "other", at)
	if err := verifyCurrentObject(context.Background(), store, a.StorageKey, upload); err != model.CheckChanged {
		t.Fatalf("retry accepted same-size replacement: %v", err)
	}
	if confirmHistoricalFile(context.Background(), store, files[0]) {
		t.Fatal("same-size replacement accepted")
	}
	for i, edit := range []func(*model.Asset){
		func(a *model.Asset) { a.StorageKey = "../test.mp4" },
		func(a *model.Asset) { a.StorageKey = "a.mp4" },
		func(a *model.Asset) { a.Url = "https://elsewhere.invalid/" + a.StorageKey },
		func(a *model.Asset) { a.Url += "?alias" },
		func(a *model.Asset) { a.CreatedAt += 86400 },
		func(a *model.Asset) { a.Size++ },
		func(a *model.Asset) { a.Size = 0 },
		func(a *model.Asset) { a.CoverUrl = a.Url },
		func(a *model.Asset) { a.Type = model.AssetTypeImage },
	} {
		x := a
		edit(&x)
		if probe(x) != nil {
			t.Fatalf("accepted ambiguous record %d", i)
		}
	}
	write(a.StorageKey, "movie", at.Add(24*time.Hour))
	if probe(a) != nil || confirmHistoricalFile(context.Background(), store, files[0]) || sameHistoricalObject(files[0], at.Add(24*time.Hour), "") {
		t.Fatal("replacement accepted")
	}
}

func TestHistoricalOSSReadOnly(t *testing.T) {
	a, at := historicalFixture()
	store := &OSSStorage{Endpoint: "example.invalid", Bucket: "test", BaseUrl: "https://media.invalid", Prefix: "app", KeyId: "test", KeySecret: "test"}
	a.Url = store.BaseUrl + "/" + store.objectKey(a.StorageKey)
	for _, name := range []string{"ok", "version", "weak", "truncated", "older", "redirect", "changed"} {
		t.Run(name, func(t *testing.T) {
			tag := `"first"`
			store.client = &http.Client{Transport: purgeTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet || r.URL.Host != "test.example.invalid" || r.URL.Path != "/app/"+a.StorageKey {
					t.Fatal("unexpected origin request")
				}
				h := http.Header{}
				h.Set("ETag", tag)
				h.Set("Last-Modified", at.UTC().Format(http.TimeFormat))
				body, status := "movie", 200
				switch name {
				case "version":
					h.Set("x-oss-version-id", "v1")
				case "weak":
					h.Set("ETag", `W/"weak"`)
				case "truncated":
					body = "mov"
				case "older":
					h.Set("Last-Modified", at.Add(-time.Hour).UTC().Format(http.TimeFormat))
				case "redirect":
					status = 302
					h.Set("Location", "https://other.invalid/")
				}
				return &http.Response{StatusCode: status, Header: h, ContentLength: 5, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			files, err := probeHistoricalAsset(context.Background(), store, a)
			if name != "ok" && name != "changed" {
				if err == nil || len(files) > 0 {
					t.Fatal("unverified object accepted")
				}
				return
			}
			if err != nil || len(files) != 1 || files[0].Checksum != testPurgeDigest("movie") {
				t.Fatal(files, err)
			}
			if name == "changed" {
				tag = `"different"`
				if store.removeVerified(context.Background(), files[0], a.StorageKey) == nil {
					t.Fatal("changed generation accepted")
				}
			}
		})
	}
}

func TestHistoricalQiniuStamp(t *testing.T) {
	modified := qiniuModified(17000000001234567)
	f := model.StorageFile{HistoricalStamp: historicalStamp(modified, "etag")}
	if modified.Unix() != 1700000000 || modified.Nanosecond() != 123456700 || sameHistoricalObject(f, modified, "different") || sameHistoricalObject(f, qiniuModified(0), "etag") {
		t.Fatal("wrong generation")
	}
}
