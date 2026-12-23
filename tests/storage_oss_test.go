package tests

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"easytv-api/model"
	"easytv-api/service"
)

// TestOSSStorageSignAndUpload 用模拟 OSS 校验签名 V1、对象路径、ACL 头与返回 URL。
func TestOSSStorageSignAndUpload(t *testing.T) {
	const secret = "test-secret"
	var got struct {
		method, path, contentType, acl, auth, date string
		body                                       string
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got.method, got.path, got.body = r.Method, r.URL.Path, string(body)
		got.contentType = r.Header.Get("Content-Type")
		got.acl = r.Header.Get("x-oss-object-acl")
		got.auth = r.Header.Get("Authorization")
		got.date = r.Header.Get("Date")
		if r.Method == http.MethodPut && r.ContentLength != int64(len(body)) {
			t.Errorf("content-length %d != %d", r.ContentLength, len(body))
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	env := map[string]string{
		"OSS_BUCKET": "easytv-media", "OSS_ENDPOINT": "oss-cn-hangzhou.aliyuncs.com",
		"OSS_ACCESS_KEY_ID": "AKID", "OSS_ACCESS_KEY_SECRET": secret,
		"OSS_BASE_URL": "https://cdn.easytv.ai", "OSS_PREFIX": "/easytv/",
	}
	getenv := func(k, def string) string {
		if v, ok := env[k]; ok {
			return v
		}
		return def
	}
	getbool := func(k string, def bool) bool { return def }
	s := service.NewOSSStorageFromEnv(getenv, getbool)
	if s == nil {
		t.Fatal("bucket set, storage should be created")
	}
	s.WithAPIBase(srv.URL)

	url, err := s.Save("2026/09/09/a.mp4", strings.NewReader("hello"))
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if url != "https://cdn.easytv.ai/easytv/2026/09/09/a.mp4" {
		t.Fatalf("url = %s", url)
	}
	if got.method != "PUT" || got.path != "/easytv/2026/09/09/a.mp4" || got.body != "hello" {
		t.Fatalf("request = %+v", got)
	}
	if got.contentType != "video/mp4" || got.acl != "public-read" {
		t.Fatalf("headers = %+v", got)
	}
	// 重算签名
	stringToSign := s.StringToSignForTest("PUT", got.contentType, got.date, "x-oss-forbid-overwrite:true\nx-oss-object-acl:public-read\n", "2026/09/09/a.mp4")
	mac := hmac.New(sha1.New, []byte(secret))
	mac.Write([]byte(stringToSign))
	want := "OSS AKID:" + base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if got.auth != want {
		t.Fatalf("authorization = %s, want %s", got.auth, want)
	}

	if err := s.Remove("2026/09/09/a.mp4"); err != model.ErrPurgePaused {
		t.Fatalf("remove: %v", err)
	}
	if got.method != "PUT" {
		t.Fatalf("保护期间不能发送删除请求: %+v", got)
	}

	// 未配置桶 → 不启用
	if service.NewOSSStorageFromEnv(func(k, def string) string { return "" }, getbool) != nil {
		t.Fatal("empty bucket must return nil")
	}
	// 路径穿越拒绝
	if _, err := s.Save("../etc/passwd", strings.NewReader("x")); err == nil {
		t.Fatal("unsafe key must be rejected")
	}
}

func TestOSSMultipartFlow(t *testing.T) {
	const secret = "test-secret"
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method+" "+r.URL.RawQuery)
		switch {
		case r.Method == http.MethodPost && r.URL.Query().Has("uploads"):
			w.Write([]byte(`<InitiateMultipartUploadResult><UploadId>up-1</UploadId></InitiateMultipartUploadResult>`))
		case r.Method == http.MethodGet && r.URL.Query().Get("uploadId") == "up-1":
			w.Write([]byte(`<ListPartsResult><Part><PartNumber>1</PartNumber><ETag>"etag-1"</ETag><Size>5</Size></Part></ListPartsResult>`))
		case r.Method == http.MethodPost && r.URL.Query().Get("uploadId") == "up-1":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodHead:
			w.Header().Set("ETag", `"etag-1"`)
			w.Header().Set("Content-Length", "5")
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.String())
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	s := service.NewOSSStorageFromEnv(func(k, def string) string {
		return map[string]string{
			"OSS_BUCKET": "easytv-media", "OSS_ENDPOINT": "oss-cn-hangzhou.aliyuncs.com",
			"OSS_ACCESS_KEY_ID": "AKID", "OSS_ACCESS_KEY_SECRET": secret,
			"OSS_BASE_URL": "https://cdn.easytv.ai", "OSS_PREFIX": "easytv",
		}[k]
	}, func(string, bool) bool { return true })
	s.WithAPIBase(srv.URL)

	id, err := s.BeginMultipart("2026/12/23/a.mp4", "video/mp4")
	if err != nil || id != "up-1" {
		t.Fatalf("initiate: id=%s err=%v", id, err)
	}
	parts, err := s.ListParts("2026/12/23/a.mp4", id)
	if err != nil || len(parts) != 1 || parts[0].ETag != `"etag-1"` {
		t.Fatalf("list: %+v %v", parts, err)
	}
	url, err := s.CompleteMultipart("2026/12/23/a.mp4", id, parts)
	if err != nil || url != "https://cdn.easytv.ai/easytv/2026/12/23/a.mp4" {
		t.Fatalf("complete: %s %v", url, err)
	}
	size, etag, ok, err := s.HeadObject("2026/12/23/a.mp4")
	if err != nil || !ok || size != 5 || etag != "etag-1" {
		t.Fatalf("head: size=%d etag=%s ok=%v err=%v", size, etag, ok, err)
	}
	partURL, err := s.PresignPart("2026/12/23/a.mp4", id, 1, 0)
	if err != nil || !strings.Contains(partURL, "partNumber=1") || !strings.Contains(partURL, "Signature=") {
		t.Fatalf("presign: %s %v", partURL, err)
	}
	if err := s.AbortMultipart("2026/12/23/a.mp4", id); err != nil {
		t.Fatal(err)
	}
	if len(methods) < 5 {
		t.Fatalf("methods = %v", methods)
	}
}

func TestDirectPartCount(t *testing.T) {
	if n := service.DirectPartCount(8<<20, service.DirectPartSize); n != 1 {
		t.Fatalf("8MiB -> %d", n)
	}
	if n := service.DirectPartCount(8<<20+1, service.DirectPartSize); n != 2 {
		t.Fatalf("8MiB+1 -> %d", n)
	}
}
