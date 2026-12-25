package service

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"easytv-api/model"
	"github.com/DATA-DOG/go-sqlmock"
)

func multipartFixture() (*OSSStorage, *model.AssetMultipartUpload) {
	store := &OSSStorage{Bucket: "examplebucket", Endpoint: "oss-cn-hangzhou.aliyuncs.com", Prefix: "demo", KeyId: "testid", KeySecret: "dummy-secret", client: http.DefaultClient, BaseUrl: "https://cdn.example.invalid"}
	u := &model.AssetMultipartUpload{Id: strings.Repeat("a", 32), StorageKey: "day/clip.mp4", UploadId: "example123", Bytes: videoPartSize + 10, Mime: "video/mp4", Name: "clip.mp4", UserId: 7, Source: model.AssetSourceUpload, RequestHash: uploadDigest("key")}
	u.DestinationHash = store.videoDestination(u)
	return store, u
}

func TestVideoMultipartInputs(t *testing.T) {
	req := VideoUploadRequest{UploadKey: strings.Repeat("x", 16), Size: 2 << 30, Name: "clip.mp4", Mime: "video/mp4"}
	u, err := req.session(7, 0)
	if err != nil || videoPartCount(u.Bytes) != 256 || videoPartBytes(u.Bytes, 256) != videoPartSize {
		t.Fatal("max size", err)
	}
	for _, mutate := range []func(*VideoUploadRequest){
		func(r *VideoUploadRequest) { r.Size++ }, func(r *VideoUploadRequest) { r.Size = 0 },
		func(r *VideoUploadRequest) { r.Mime = "image/png" }, func(r *VideoUploadRequest) { r.Name = "bad.html" },
		func(r *VideoUploadRequest) { r.UploadKey = "a" }, func(r *VideoUploadRequest) { r.ProjectId = -1 },
		func(r *VideoUploadRequest) { r.Source = "cover" }, func(r *VideoUploadRequest) { r.LibraryCategory = "invalid" },
	} {
		bad := req
		mutate(&bad)
		if _, err := bad.session(7, 0); err == nil {
			t.Fatalf("invalid input accepted: %+v", bad)
		}
	}
	other, _ := req.session(9, 0)
	if u.RequestHash == other.RequestHash {
		t.Fatal("cross-user key collision")
	}
	t.Setenv("OSS_MULTIPART_ENABLED", "false")
	result, err := InitVideoUpload(context.Background(), 7, 0, req)
	if err != nil || result.Enabled {
		t.Fatal("feature flag did not preserve normal uploads")
	}
}

func TestVideoMultipartBoundSignedURL(t *testing.T) {
	// 按阿里云 OSS Go SDK v2 signer/v4.go 的 canonical request 格式，
	// 用独立的 HMAC 实现预先计算测试向量，覆盖 Content-Length 和分片参数。
	store, u := multipartFixture()
	now := time.Date(2026, 1, 3, 4, 5, 6, 0, time.UTC)
	raw, err := store.signVideoPart(u, 2, now)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	q := parsed.Query()
	if strings.Contains(raw, store.KeySecret) || parsed.Host != "examplebucket.oss-cn-hangzhou.aliyuncs.com" || parsed.Path != "/demo/day/clip.mp4" ||
		q.Get("partNumber") != "2" || q.Get("uploadId") != u.UploadId || q.Get("x-oss-additional-headers") != "content-length;host" ||
		q.Get("x-oss-expires") != "600" || q.Get("x-oss-credential") != "testid/20260103/cn-hangzhou/oss/aliyun_v4_request" ||
		q.Get("x-oss-signature") != "68de747e4e5cabee9e6ad77e51ce9cf6fd4ff743ce0745e72c9b7f1b679f638c" {
		t.Fatal("invalid OSS V4 URL")
	}
	u.Bytes++
	changed, _ := store.signVideoPart(u, 2, now)
	if changed == raw {
		t.Fatal("size not signed")
	}
	for _, n := range []int{0, -1, 3, 9999999} {
		if _, err := store.signVideoPart(u, n, now); !errors.Is(err, errMultipartSize) {
			t.Fatalf("part %d", n)
		}
	}
}

func TestVideoMultipartHeaderSDKVector(t *testing.T) {
	// 直接核对 OSS Go SDK v2 TestV4AuthHeader 的公开测试向量，覆盖特殊字符和空参数。
	// https://github.com/aliyun/alibabacloud-oss-go-sdk-v2/blob/master/oss/signer/signer_test.go#L272-L315
	store := &OSSStorage{Bucket: "bucket", Endpoint: "oss-cn-hangzhou.aliyuncs.com", KeyId: "ak", KeySecret: "sk"}
	key := "1234+-/123/1.txt"
	req, err := http.NewRequest("PUT", store.objectURL(key), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.URL.RawQuery = url.Values{"param1": {"value1"}, "+param1": {"value3"}, "|param1": {"value4"}, "+param2": {""}, "|param2": {""}, "param2": {""}}.Encode()
	req.Header.Set("Content-Type", "text/plain")
	req.Header.Set("abc", "value")
	if err = store.signVideoRequestAt(req, map[string]string{"x-oss-head1": "value"}, key, time.Unix(1702743657, 0)); err != nil {
		t.Fatal(err)
	}
	const expected = "OSS4-HMAC-SHA256 Credential=ak/20231216/cn-hangzhou/oss/aliyun_v4_request,Signature=e21d18daa82167720f9b1047ae7e7f1ce7cb77a31e8203a7d5f4624fa0284afe"
	if req.Header.Get("Authorization") != expected {
		t.Error("signature differs from official SDK test vector")
	}
}

func TestVideoMultipartHeaderSubresource(t *testing.T) {
	// 预期值由独立的 .NET HMAC 实现生成。指定测试时间，无需访问实际 OSS。
	store, u := multipartFixture()
	now := time.Date(2026, 1, 3, 4, 5, 6, 0, time.UTC)
	const prefix = "OSS4-HMAC-SHA256 Credential=testid/20260103/cn-hangzhou/oss/aliyun_v4_request,Signature="
	for _, tc := range []struct {
		method, query string
		headers       map[string]string
		digest        string
	}{
		{"POST", "?uploads", map[string]string{"Content-Type": "video/mp4", uploadMarker: "sample", "x-oss-object-acl": "private"}, "42afe5c85a8f45a1c600f9bf536f489d1497fc67b0a362d01b0470ad8fd1637f"},
		{"GET", "?uploadId=example123", nil, "33fb424647bcfb7e0193559c2a9c74ad172ae92d59967282c6335c51c4ff18c1"},
		{"DELETE", "?uploadId=example123", nil, "c6329ae0e2cf2901eb3ada2cfcee06ea81253f59362ba95e128820e9e307f59b"},
		{"PUT", "?acl", map[string]string{"x-oss-object-acl": "public-read"}, "5ac119522034f4c0329aa2ac18360e6096c7c8581a66a8bc487f6053638976f8"},
		{"HEAD", "", nil, "9edd6687a0147054bf1c02205bdc9c6f500bfaa19370b264ef9f453381f24ed1"},
	} {
		for _, base := range []string{"https://examplebucket.oss-cn-hangzhou-internal.aliyuncs.com", "http://127.0.0.1:1234"} {
			req, err := http.NewRequest(tc.method, base+"/demo/day/clip.mp4"+tc.query, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err = store.signVideoRequestAt(req, tc.headers, u.StorageKey, now); err != nil {
				t.Fatal(err)
			}
			if req.Header.Get("Authorization") != prefix+tc.digest || req.Header.Get("x-oss-content-sha256") != "UNSIGNED-PAYLOAD" || req.Header.Get("x-oss-date") != "20260103T040506Z" {
				t.Errorf("incorrect V4 signature for %s %s", tc.method, tc.query)
			}
		}
	}
}

func setupMultipartSession(t *testing.T) (sqlmock.Sqlmock, *model.AssetMultipartUpload) {
	t.Helper()
	m := reservationDB(t, true)
	store, u := multipartFixture()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("polling and signing must not query OSS")
		w.WriteHeader(500)
	}))
	t.Cleanup(server.Close)
	store.WithAPIBase(server.URL)
	t.Setenv("OSS_MULTIPART_ENABLED", "true")
	t.Setenv("OSS_INTERNAL_ENDPOINT", "")
	storageConfigMu.Lock()
	oldStore := DefaultStorage
	DefaultStorage = store
	storageConfigMu.Unlock()
	mediaBinsMu.Lock()
	oldProbe := ffprobeBin
	ffprobeBin = "missing-ffprobe"
	mediaBinsMu.Unlock()
	t.Cleanup(func() {
		storageConfigMu.Lock()
		DefaultStorage = oldStore
		storageConfigMu.Unlock()
		mediaBinsMu.Lock()
		ffprobeBin = oldProbe
		mediaBinsMu.Unlock()
	})
	return m, u
}

func TestVideoMultipartSignBatch(t *testing.T) {
	m, u := setupMultipartSession(t)
	u.Bytes = 7*videoPartSize + 19
	for _, tc := range []struct {
		first int
		parts []int
	}{
		{0, nil}, {1, []int{}}, {1, []int{2, 3}}, {1, []int{1, 1}}, {1, []int{1, 0}}, {-1, nil},
		{1, []int{1, 257}}, {1, []int{1, 2, 3, 4, 5, 6, 7}},
	} {
		if data, err := SignVideoParts(u.UserId, 0, u.Id, tc.first, tc.parts); !errors.Is(err, errMultipartSize) || data != nil {
			t.Fatalf("invalid batch accepted: %+v, %v", tc, err)
		}
	}
	for _, parts := range [][]int{nil, {1, 3, 4, 5, 7, 8}, {1, 9}} {
		// 每批只有一次会话查询及一次预占查询，超出本文件实际分片数时整批失败。
		m.ExpectQuery("SELECT .*asset_multipart_upload.*id = .* AND user_id = .* AND request_team_id = ").WithArgs(u.Id, u.UserId, 0).
			WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "name", "mime", "source", "bytes", "request_hash", "storage_key", "destination_hash", "upload_id"}).
				AddRow(u.Id, u.UserId, u.Name, u.Mime, u.Source, u.Bytes, u.RequestHash, u.StorageKey, u.DestinationHash, u.UploadId))
		m.ExpectQuery("SELECT .*storage_reservation.*request_hash = .* AND attempt = ").WithArgs(u.RequestHash, uploadDigest(u.StorageKey)).
			WillReturnRows(sqlmock.NewRows([]string{"user_id", "state", "payload_hash", "expires_at"}).AddRow(u.UserId, model.ReservationHeld, videoPayload(u), time.Now().Unix()+600))
		data, err := SignVideoParts(u.UserId, 0, u.Id, 1, parts)
		if len(parts) == 2 {
			if !errors.Is(err, errMultipartSize) || data != nil {
				t.Fatal("returned partial batch", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(data)
		if err != nil || !strings.Contains(data.URL, "partNumber=1&") {
			t.Fatal("missing first part", err)
		}
		if parts == nil {
			if data.URLs != nil || strings.Contains(string(body), `"urls"`) {
				t.Fatal("legacy format changed")
			}
			continue
		}
		if len(data.URLs) != len(parts) || data.URLs[1] != data.URL || !strings.Contains(string(body), `"8":`) {
			t.Fatal("incomplete batch")
		}
		for _, part := range parts {
			if !strings.Contains(data.URLs[part], fmt.Sprintf("partNumber=%d&", part)) {
				t.Fatal("incorrect signed part", part)
			}
		}
	}
}

func TestVideoMultipartPollProcessing(t *testing.T) {
	m, u := setupMultipartSession(t)
	req := VideoUploadRequest{UploadKey: strings.Repeat("k", 32), Size: u.Bytes, Name: u.Name, Mime: u.Mime}
	input, err := req.session(u.UserId, 0)
	if err != nil {
		t.Fatal(err)
	}
	until := time.Now().Unix() + 600
	for _, state := range []string{model.ReservationHeld, model.ReservationReleased, model.ReservationCommitted} {
		m.ExpectQuery("SELECT .*asset_multipart_upload.*request_hash = ").WithArgs(input.RequestHash, u.UserId, 0).
			WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "name", "mime", "source", "bytes", "request_hash", "storage_key", "destination_hash", "lease_until"}).
				AddRow(u.Id, u.UserId, u.Name, u.Mime, u.Source, u.Bytes, input.RequestHash, u.StorageKey, u.DestinationHash, until))
		m.ExpectQuery("SELECT .*storage_reservation.*request_hash = .* AND attempt = ").WithArgs(input.RequestHash, uploadDigest(u.StorageKey)).
			WillReturnRows(sqlmock.NewRows([]string{"user_id", "state", "asset_id", "payload_hash", "expires_at"}).AddRow(u.UserId, state, 22, videoPayload(u), until))
		if state == model.ReservationCommitted {
			m.ExpectQuery("SELECT .*asset.*user_id = .* AND team_id = .* AND project_id = ").WithArgs(22, u.UserId, 0, 0).
				WillReturnRows(sqlmock.NewRows([]string{"id", "storage_key"}).AddRow(22, u.StorageKey))
		}
		status, err := InitVideoUpload(context.Background(), u.UserId, 0, req)
		if err != nil || !status.Enabled || status.SessionId != u.Id || status.Processing != (state == model.ReservationHeld) ||
			status.Expired != (state == model.ReservationReleased) || (status.Asset != nil) != (state == model.ReservationCommitted) || len(status.Parts) != 0 {
			t.Fatalf("%s: %+v %v", state, status, err)
		}
	}
}

func movieFixture() []byte {
	box := func(kind string, parts ...[]byte) []byte {
		data := append([]byte("0000"+kind), bytes.Join(parts, nil)...)
		binary.BigEndian.PutUint32(data, uint32(len(data)))
		return data
	}
	mv, tk, h := make([]byte, 100), make([]byte, 84), make([]byte, 24)
	put := binary.BigEndian.PutUint32
	put(mv[12:], 1000)
	put(mv[16:], 151045)
	put(tk[76:], 2560<<16)
	put(tk[80:], 1440<<16)
	copy(h[8:], "vide")
	return bytes.Join([][]byte{box("ftyp", []byte("isom0000")), box("mdat", make([]byte, 256<<10)), box("moov", box("mvhd", mv), box("trak", box("tkhd", tk), box("mdia", box("hdlr", h))))}, nil)
}

func TestVideoMultipartVerifyMP4(t *testing.T) {
	store, u := multipartFixture()
	var video io.ReadSeeker = bytes.NewReader(movieFixture())
	if file := os.Getenv("EASYTV_TEST_MP4"); file != "" {
		f, err := os.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		video = f
	}
	u.Bytes, _ = video.Seek(0, io.SeekEnd)
	var received atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(uploadMarker, u.Id)
		w.Header().Set("ETag", "\"fixed\"")
		switch r.Method {
		case "HEAD":
			w.Header().Set("Content-Length", fmt.Sprint(u.Bytes))
		case "GET":
			var start, end int64
			if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil || end-start >= 64<<10 || r.Header.Get("If-Match") != "\"fixed\"" {
				t.Error("expected conditional range")
				w.WriteHeader(400)
				return
			}
			received.Add(end - start + 1)
			http.ServeContent(w, r, "test.mp4", time.Time{}, video)
		case "PUT":
			if r.URL.RawQuery != "acl" || r.Header.Get("x-oss-object-acl") != "default" {
				t.Error("invalid acl")
			}
		default:
			t.Error("unexpected request")
		}
	}))
	defer server.Close()
	store.WithAPIBase(server.URL)
	a := store.videoAsset(u)
	etag, err := store.verifyVideo(context.Background(), u, a)
	t.Logf("read %d of %d bytes, %dx%d %.3fs", received.Load(), u.Bytes, a.Width, a.Height, a.Duration)
	if err != nil || etag != "fixed" || a.Width != 2560 || a.Height != 1440 || a.Duration != 151.045 || received.Load() >= u.Bytes || received.Load() > 12*65536 {
		t.Fatalf("verification failed %v", err)
	}
}

func TestVideoMultipartIndexValidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func([]byte)
		valid  bool
	}{
		{"quarter_turn", func(data []byte) {
			tk := data[bytes.Index(data, []byte("tkhd"))+4:]
			binary.BigEndian.PutUint32(tk[44:], 65536)
			binary.BigEndian.PutUint32(tk[52:], 0xffff0000)
		}, true},
		{"audio_only", func(data []byte) { copy(data[bytes.Index(data, []byte("vide")):], "soun") }, false},
		{"oversize_box", func(data []byte) { binary.BigEndian.PutUint32(data[16:], 0xffffffff) }, false},
		{"zero_scale", func(data []byte) { binary.BigEndian.PutUint32(data[bytes.Index(data, []byte("mvhd"))+16:], 0) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := movieFixture()
			tc.change(data)
			r := videoHeader{size: int64(len(data)), data: data}
			a := &model.Asset{}
			if err := r.movie(a); (err == nil) != tc.valid || tc.valid && (a.Width != 1440 || a.Height != 2560) {
				t.Fatalf("rotation or index validation: %+v %v", a, err)
			}
		})
	}
}

func TestVideoMultipartRotation(t *testing.T) {
	for _, meta := range []string{`"tags":{"rotate":"270"}`, `"side_data_list":[{"rotation":-90}]`, `"tags":{"rotate":"0"},"side_data_list":[{"rotation":90}]`} {
		data := fmt.Sprintf(`{"format":{"duration":"2.5"},"streams":[{"codec_type":"video","width":1920,"height":1080,%s},{"codec_type":"audio"}]}`, meta)
		d, w, h, audio := parseMediaInfo([]byte(data))
		if d != 2.5 || w != 1080 || h != 1920 || !audio {
			t.Fatal("missing display rotation", meta, d, w, h, audio)
		}
	}
}

func TestVideoMultipartMergeAndRecovery(t *testing.T) {
	store, u := multipartFixture()
	u.UploadId = ""
	merged := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "OSS4-HMAC-SHA256 Credential=") || r.URL.Path != "/demo/day/clip.mp4" {
			t.Error("unexpected request")
		}
		switch r.Method + " " + r.URL.RawQuery {
		case "POST uploads":
			if r.Header.Get(uploadMarker) != u.Id || r.Header.Get("Content-Type") != "video/mp4" || r.Header.Get("x-oss-object-acl") != "private" {
				t.Error("invalid metadata")
			}
			io.WriteString(w, "<InitiateMultipartUploadResult><UploadId>example123</UploadId></InitiateMultipartUploadResult>")
		case "GET uploadId=example123":
			if merged {
				w.WriteHeader(404)
				return
			}
			fmt.Fprintf(w, "<ListPartsResult><Part><PartNumber>2</PartNumber><Size>10</Size><ETag>second</ETag></Part><Part><PartNumber>1</PartNumber><Size>%d</Size><ETag>first</ETag></Part></ListPartsResult>", videoPartSize)
		case "POST uploadId=example123":
			var data struct{ Part []ossVideoPart }
			if err := xml.NewDecoder(r.Body).Decode(&data); err != nil || len(data.Part) != 2 || data.Part[0].ETag != "first" || data.Part[1].ETag != "second" || data.Part[0].Size != 0 ||
				r.Header.Get("x-oss-forbid-overwrite") != "true" || r.Header.Get("x-oss-object-acl") != "private" {
				t.Error("incorrect completion body")
			}
			merged = true
			io.WriteString(w, "<CompleteMultipartUploadResult/>")
		case "HEAD ":
			w.Header().Set(uploadMarker, u.Id)
			w.Header().Set("Content-Length", fmt.Sprint(u.Bytes))
		default:
			t.Errorf("unexpected operation: %v", r.URL)
			w.WriteHeader(400)
		}
	}))
	defer server.Close()
	store.WithAPIBase(server.URL)
	ctx := context.Background()
	if err := store.startVideo(ctx, u); err != nil {
		t.Fatal(err)
	}
	if err := store.mergeVideo(ctx, u); err != nil {
		t.Fatal(err)
	}
	if err := store.mergeVideo(ctx, u); err != nil {
		t.Fatal("lost response retry", err)
	}
}

func TestVideoMultipartRejectMismatchedParts(t *testing.T) {
	store, u := multipartFixture()
	for _, parts := range []string{"", "<IsTruncated>true</IsTruncated>", "<Part><PartNumber>2</PartNumber><Size>11</Size><ETag>x</ETag></Part>", strings.Repeat("<Part><PartNumber>2</PartNumber><Size>10</Size><ETag>x</ETag></Part>", 2)} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "GET" {
				t.Error("must not merge invalid parts")
			}
			fmt.Fprintf(w, "<ListPartsResult>%s</ListPartsResult>", parts)
		}))
		store.WithAPIBase(server.URL)
		err := store.mergeVideo(context.Background(), u)
		server.Close()
		if !errors.Is(err, errMultipartSize) {
			t.Fatal("accepted malformed listing", parts, err)
		}
	}
}

func TestVideoMultipartRejectUnverifiedObject(t *testing.T) {
	store, u := multipartFixture()
	u.Bytes = 16
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" && r.Method != "HEAD" {
			t.Error("unverified object must stay private")
		}
		w.Header().Set(uploadMarker, u.Id)
		w.Header().Set("ETag", "\"fixed\"")
		http.ServeContent(w, r, "test.mp4", time.Time{}, strings.NewReader(strings.Repeat("x", 16)))
	}))
	defer server.Close()
	store.WithAPIBase(server.URL)
	if _, err := store.verifyVideo(context.Background(), u, store.videoAsset(u)); !errors.Is(err, errMultipartVideo) {
		t.Fatal(err)
	}
}

func TestVideoMultipartReservationReplay(t *testing.T) {
	_, u := multipartFixture()
	m := reservationDB(t, true)
	for _, state := range []string{model.ReservationHeld, model.ReservationReleased, model.ReservationCommitted} {
		m.ExpectQuery("SELECT .*storage_reservation.*request_hash = .* AND attempt = ").WithArgs(u.RequestHash, uploadDigest(u.StorageKey)).
			WillReturnRows(sqlmock.NewRows([]string{"user_id", "state", "asset_id", "payload_hash", "expires_at"}).AddRow(u.UserId, state, 22, videoPayload(u), 1))
		if state == model.ReservationCommitted {
			m.ExpectQuery("SELECT .*asset.*user_id = .* AND team_id = .* AND project_id = ").WithArgs(22, u.UserId, u.TeamId, u.ProjectId).
				WillReturnRows(sqlmock.NewRows([]string{"id", "storage_key"}).AddRow(22, u.StorageKey))
		}
		_, a, err := loadVideoReservation(u)
		if state == model.ReservationCommitted {
			if err != nil || a.Id != 22 {
				t.Fatal("committed retry failed", err)
			}
		} else if !errors.Is(err, errUploadExpired) {
			t.Fatal("stale attempt", err)
		}
	}
}
