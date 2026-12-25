package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"easytv-api/model"
)

func TestPlaybackSourceAndProfiles(t *testing.T) {
	t.Setenv("COMMUNITY_IMS_ENABLED", "false")
	if job, err := PreparePlayback(nil); job != nil || err != nil {
		t.Fatal("legacy path must not require OSS/IMS")
	}
	s := &OSSStorage{Bucket: "demo", BaseUrl: "https://video.example", Prefix: "app", Endpoint: "oss-cn-hangzhou.aliyuncs.com"}
	a := model.Asset{Id: 2, UserId: 4, StorageKey: "2026/input.mp4", Url: "https://video.example/app/2026/input.mp4", Type: model.AssetTypeVideo}
	if _, err := playbackSource(s, &a); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"../input.mp4", "playback/v1/stale/master.m3u8", "../x", "file?process=1", "x%2f..%2fy", "a//b", "/video.mov"} {
		a.StorageKey = v
		a.Url = s.BaseUrl + "/" + s.objectKey(v)
		if _, err := playbackSource(s, &a); err == nil {
			t.Fatalf("unsafe input %s", v)
		}
	}
}

func TestPlaybackOutputLadder(t *testing.T) {
	for _, tc := range []struct {
		w, h int
		want string
	}{
		{3840, 2160, "640x360 854x480 1280x720 1920x1080 3840x2160"},
		{2160, 3840, "360x640 480x854 720x1280 1080x1920 2160x3840"},
		{2560, 1440, "640x360 854x480 1280x720 1920x1080 2560x1440"},
		{1600, 1600, "360x360 480x480 720x720 1080x1080 1600x1600"},
		{1080, 1920, "360x640 480x854 720x1280 1080x1920"},
		{1280, 720, "640x360 854x480 1280x720"},
		{640, 360, "640x360 640x360"},
		{1024, 1024, "360x360 480x480 720x720 1024x1024"},
		{1920, 800, "640x266 1152x480 1728x720 1920x800"},
		{8192, 4096, "640x320 960x480 1440x720 2160x1080 4096x2048"},
		{1921, 1081, "640x360 852x480 1280x720 1920x1080"},
		{127, 640, ""}, {1920, 128, ""}, {65537, 4096, ""},
	} {
		out, err := playbackOutputs(&model.PlaybackJob{Attempt: 1, PlaybackKey: "v", Width: tc.w, Height: tc.h})
		if (err != nil) != (tc.want == "") {
			t.Fatalf("%+v %v", tc, err)
		}
		var got string
		for i, o := range out {
			if o.Width > tc.w || o.Height > tc.h || o.Width%2 != 0 || o.Height%2 != 0 {
				t.Fatalf("%+v invalid dimensions %+v", tc, o)
			}
			name := "preview.mp4"
			if i > 0 {
				name = fmt.Sprintf("%dp/index.m3u8", min(o.Width, o.Height))
			}
			if o.Key != "playback/v1/v/1/"+name {
				t.Fatalf("%+v invalid path %+v", tc, o)
			}
			got += fmt.Sprintf("%dx%d ", o.Width, o.Height)
		}
		if strings.TrimSpace(got) != tc.want {
			t.Fatalf("%+v got %q", tc, got)
		}
	}
}

func TestPlaybackLegacyOutputLadder(t *testing.T) {
	previous, err := playbackOutputs(&model.PlaybackJob{Profile: model.PlaybackFiveTiersV2, Width: 3840, Height: 2160})
	if err != nil || len(previous) != 6 || previous[4].Height != 1440 || previous[4].Bitrate != 9904 || previous[5].Height != 2160 {
		t.Fatalf("v2 retry must keep all five variants: %+v %v", previous, err)
	}
	for _, tc := range []struct {
		w, h int
		want string
	}{
		{3840, 2160, "preview.mp4:640x360 720p/index.m3u8:1280x720 1080p/index.m3u8:1920x1080"},
		{640, 360, "preview.mp4:640x360 720p/index.m3u8:640x360"},
		{900, 1920, "preview.mp4:300x640 720p/index.m3u8:600x1280 1080p/index.m3u8:900x1920"},
	} {
		out, err := playbackOutputs(&model.PlaybackJob{Attempt: 2, PlaybackKey: "old", Width: tc.w, Height: tc.h, Profile: model.PlaybackTwoTiersV1})
		var got []string
		for _, o := range out {
			got = append(got, fmt.Sprintf("%s:%dx%d", strings.TrimPrefix(o.Key, "playback/v1/old/2/"), o.Width, o.Height))
		}
		if err != nil || strings.Join(got, " ") != tc.want {
			t.Fatalf("%+v old outputs changed: %v err=%v", tc, got, err)
		}
	}
}

func TestPlaybackIMSCacheHint(t *testing.T) {
	const key = "playback/v1/a/1/720p/index.m3u8"
	const list = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-ALLOW-CACHE:%s\n#EXT-X-TARGETDURATION:3\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:3.000000,\nindex-00001.ts\n#EXT-X-ENDLIST\n"
	for _, hint := range []string{"YES", "NO", "YES:extra", "YES\n#EXT-X-KEY:URI=x"} {
		segments, total, err := parsePlaybackList(&OSSStorage{}, key, []byte(fmt.Sprintf(list, hint)))
		if hint != "YES" && hint != "NO" {
			if err == nil {
				t.Fatalf("accepted unexpected tag %q", hint)
			}
			continue
		}
		if err != nil || len(segments) != 1 || total != 3 || segments[0].key != "playback/v1/a/1/720p/index-00001.ts" {
			t.Fatalf("IMS cache hint %q: %v %v", hint, segments, err)
		}
	}
}

func TestPlaybackListRejectsUnsafeOrIncompleteMedia(t *testing.T) {
	s := &OSSStorage{BaseUrl: "https://media.example", Prefix: "a"}
	head := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.0,\n"
	end := "\n#EXT-X-ENDLIST\n"
	key := "playback/v1/a/720p/index.m3u8"
	for _, line := range []string{"https://media.example/a/playback/v1/a/720p/a.ts", "a.ts", "./a.ts"} {
		segs, total, err := parsePlaybackList(s, key, []byte(head+line+end))
		if err != nil || total != 6 || len(segs) != 1 || segs[0].key != "playback/v1/a/720p/a.ts" {
			t.Fatalf("%v %v", segs, err)
		}
	}
	for _, data := range []string{head + "a.ts", head + "../a.ts" + end, head + "https://other.example/a.ts" + end,
		head + "a.ts?token=leak" + end, head + "a.ts\n#EXTINF:2,\na.ts" + end, head + "#EXT-X-KEY:URI=x\na.ts" + end,
		head + "a.ts\n#EXTINF:NaN,\nb.ts" + end, head + end} {
		if _, _, err := parsePlaybackList(s, key, []byte(data)); err == nil {
			t.Fatalf("accepted %s", data)
		}
	}
}

func TestPlaybackRetryClassification(t *testing.T) {
	ctx := context.Background()
	job := &model.PlaybackJob{Width: 3840, Height: 2160, ParentJobId: "parent"}
	for _, tc := range []struct {
		code int
		want string
	}{
		{0, "transient"}, {408, "transient"}, {429, "transient"}, {503, "transient"}, {403, "output"}, {404, "output"},
	} {
		transport := imsTransport(func(r *http.Request) (*http.Response, error) {
			if tc.code == 0 {
				return nil, errors.New("connection lost")
			}
			return imsReply(tc.code, "{}")
		})
		store := &OSSStorage{Bucket: "demo", Endpoint: "oss-cn-hangzhou.aliyuncs.com", KeyId: "id", KeySecret: "test", client: &http.Client{Transport: transport}}
		const key = "playback/v1/key/1/preview.mp4"
		_, getErr := playbackRead(ctx, store, key, 32)
		_, headErr := playbackSize(ctx, store, key)
		putErr := putPlaybackList(ctx, store, "playback/v1/key/1/master.m3u8", []byte("#EXTM3U"))
		checkErr := checkPlaybackSegments(ctx, store, []playbackSegment{{key: key}}, IMSOutput{})
		for _, err := range []error{getErr, headErr, putErr, checkErr} {
			if playbackFailure(err) != tc.want {
				t.Fatalf("OSS HTTP %d, got %v, want %s", tc.code, err, tc.want)
			}
		}
		err := runPlaybackStep(ctx, imsTestClient(t, transport), store, job)
		if tc.want == "transient" && playbackFailure(err) != "transient" || tc.want != "transient" && !IsIMSTerminal(err) {
			t.Fatalf("IMS HTTP %d, got %v", tc.code, err)
		}
	}
	if playbackFailure(context.DeadlineExceeded) != "transient" || playbackFailure(errPlaybackOutput) != "output" {
		t.Fatal("timeout and invalid content must be distinct")
	}
}

type playbackFakeClient struct {
	token string
	count int
}

func (m *playbackFakeClient) probePlayback(context.Context, *model.PlaybackJob) error {
	return errPlaybackSource
}

func (m *playbackFakeClient) Submit(_ context.Context, key, token string, outputs []IMSOutput) (string, error) {
	m.count++
	if key != "source.mp4" || len(outputs) != 4 || token == "" || m.token != "" && m.token != token {
		return "", errors.New("unexpected submission")
	}
	m.token = token
	if m.count == 1 {
		return "", errors.New("lost submission response")
	}
	return "parent", nil
}
func (m *playbackFakeClient) Poll(_ context.Context, id string, outputs []IMSOutput) (bool, error) {
	if id != "parent" {
		return false, errors.New("wrong cloud job")
	}
	return true, nil
}

func TestPlaybackEndToEnd(t *testing.T) {
	ctx := context.Background()
	job := &model.PlaybackJob{Width: 1080, Height: 1920, Duration: 2, Attempt: 1, PlaybackKey: "abc", InputKey: "source.mp4", Status: model.PlaybackProcessing}
	client := new(playbackFakeClient)
	var mu sync.Mutex
	objects := map[string][]byte{
		"preview.mp4":     []byte("\x00\x00\x00\x18ftypisom"),
		"480p/index.m3u8": []byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1,\n0.ts\n#EXTINF:1,\n1.ts\n#EXT-X-ENDLIST\n"),
		"480p/0.ts":       []byte("placeholder"),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" || !strings.HasPrefix(r.URL.Path, "/prefix/playback/v1/abc/1/") {
			http.Error(w, "invalid", 400)
			return
		}
		key := strings.TrimPrefix(r.URL.Path, "/prefix/playback/v1/abc/1/")
		mu.Lock()
		defer mu.Unlock()
		data, ok := objects[key]
		if r.Method == "PUT" {
			if r.Header.Get("Content-Type") != "application/vnd.apple.mpegurl" || r.Header.Get("x-oss-forbid-overwrite") != "true" {
				w.WriteHeader(400)
				return
			}
			if ok {
				w.WriteHeader(409)
				return
			}
			objects[key], _ = io.ReadAll(r.Body)
			w.WriteHeader(200)
			return
		}
		if !ok {
			http.NotFound(w, r)
			return
		}
		if r.Method == "GET" && strings.HasSuffix(key, ".ts") && !strings.HasPrefix(r.URL.Query().Get("x-oss-process"), "video/snapshot,t_0,") {
			t.Error("expected cloud snapshot")
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		if r.Method == "GET" {
			_, _ = w.Write(data)
		}
	}))
	defer srv.Close()
	store := (&OSSStorage{Bucket: "demo", Endpoint: "oss-cn-hangzhou.aliyuncs.com", KeyId: "id", KeySecret: "test", Prefix: "prefix", BaseUrl: "https://edge.example", client: srv.Client()}).WithAPIBase(srv.URL)
	step := func() error { return runPlaybackStep(ctx, client, store, job) }
	if playbackFailure(step()) != "transient" || job.ParentJobId != "" {
		t.Fatal("expected lost response")
	}
	if err := step(); err != nil || job.ParentJobId != "parent" {
		t.Fatalf("idempotent submission %v", err)
	}
	if err := step(); !errors.Is(err, errPlaybackOutput) || job.HLSUrl != "" || job.Status == model.PlaybackReady || client.count != 2 {
		t.Fatalf("missing segment %v", err)
	}
	t.Run("decode_and_publish", func(t *testing.T) {
		for _, size := range []struct{ w, h int }{{480, 854}, {720, 1280}, {1080, 1920}} {
			var frame bytes.Buffer
			if err := jpeg.Encode(&frame, image.NewGray(image.Rect(0, 0, size.w, size.h)), nil); err != nil {
				t.Fatal(err)
			}
			data := frame.Bytes()
			mu.Lock()
			dir := fmt.Sprintf("%dp/", size.w)
			objects[dir+"index.m3u8"] = objects["480p/index.m3u8"]
			objects[dir+"0.ts"] = data
			objects[dir+"1.ts"] = data
			mu.Unlock()
		}
		segments := []playbackSegment{{key: "playback/v1/abc/1/720p/0.ts"}}
		if err := checkPlaybackSegments(ctx, store, segments, IMSOutput{Width: 1280, Height: 720}); !errors.Is(err, errPlaybackOutput) {
			t.Fatal("accepted portrait frames for a landscape rendition")
		}
		if err := step(); err != nil {
			t.Fatal(err)
		}
		if err := step(); err != nil {
			t.Fatalf("replay with existing immutable manifest: %v", err)
		}
		var inventory map[string]int64
		if json.Unmarshal([]byte(job.Inventory), &inventory) != nil || len(inventory) != 14 || job.Status != model.PlaybackReady ||
			job.HLSUrl != "https://edge.example/prefix/playback/v1/abc/1/master.m3u8" || client.count != 2 {
			t.Fatalf("incomplete write: %+v", job)
		}
		mu.Lock()
		defer mu.Unlock()
		for _, target := range []string{"480x854\n480p", "720x1280\n720p", "1080x1920\n1080p"} {
			if !bytes.Contains(objects["master.m3u8"], []byte("RESOLUTION="+target+"/stream.m3u8")) {
				t.Fatalf("missing HLS variant %s", target)
			}
		}
		if bytes.Contains(objects["master.m3u8"], []byte("preview.mp4")) || !bytes.Contains(objects["720p/stream.m3u8"], []byte("1.ts")) {
			t.Fatal("unexpected HLS paths")
		}
	})
}
