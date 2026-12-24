package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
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
	for _, tc := range []struct {
		w, h int
		want string
	}{
		{3840, 2160, "640x360 1280x720 1920x1080 "}, {1080, 1920, "360x640 720x1280 1080x1920 "},
		{640, 360, "640x360 640x360 "}, {1024, 1024, "360x360 720x720 1024x1024 "}, {127, 640, ""},
	} {
		out, err := playbackOutputs(&model.PlaybackJob{Attempt: 1, PlaybackKey: "v", Width: tc.w, Height: tc.h})
		if (err != nil) != (tc.want == "") {
			t.Fatalf("%+v %v", tc, err)
		}
		var got string
		for _, o := range out {
			got += fmt.Sprintf("%dx%d ", o.Width, o.Height)
		}
		if got != tc.want {
			t.Fatalf("%+v got %q", tc, got)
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

type playbackFakeClient struct {
	token string
	count int
}

func (m *playbackFakeClient) Submit(_ context.Context, key, token string, outputs []IMSOutput) (string, error) {
	m.count++
	if key != "source.mp4" || len(outputs) != 2 || token == "" || m.token != "" && m.token != token {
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
	job := &model.PlaybackJob{Width: 640, Height: 360, Duration: 2, Attempt: 1, PlaybackKey: "abc", InputKey: "source.mp4", Status: model.PlaybackProcessing}
	client := new(playbackFakeClient)
	var mu sync.Mutex
	objects := map[string][]byte{
		"preview.mp4":     []byte("\x00\x00\x00\x18ftypisom"),
		"720p/index.m3u8": []byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1,\n0.ts\n#EXTINF:1,\n1.ts\n#EXT-X-ENDLIST\n"),
		"720p/0.ts":       []byte("placeholder"),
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
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		if r.Method == "GET" {
			_, _ = w.Write(data)
		}
	}))
	defer srv.Close()
	store := (&OSSStorage{Bucket: "demo", Endpoint: "oss-cn-hangzhou.aliyuncs.com", KeyId: "id", KeySecret: "test", Prefix: "prefix", BaseUrl: "https://edge.example", client: srv.Client()}).WithAPIBase(srv.URL)
	step := func() error { return runPlaybackStep(ctx, client, store, job) }
	if step() == nil || job.ParentJobId != "" {
		t.Fatal("expected lost response")
	}
	if err := step(); err != nil || job.ParentJobId != "parent" {
		t.Fatalf("idempotent submission %v", err)
	}
	if err := step(); !errors.Is(err, errPlaybackOutput) || job.HLSUrl != "" || job.Status == model.PlaybackReady || client.count != 2 {
		t.Fatalf("missing segment %v", err)
	}
	t.Run("decode_and_publish", func(t *testing.T) {
		if !FFmpegAvailable() || !FFprobeAvailable() {
			t.Skip("requires ffmpeg and ffprobe for TS checks")
		}
		data, err := exec.CommandContext(ctx, FFmpegBin(), "-loglevel", "error", "-f", "lavfi", "-i", "color=size=640x360:rate=24:duration=1", "-c:v", "libx264", "-threads", "1", "-f", "mpegts", "pipe:1").Output()
		if err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		objects["720p/0.ts"] = data
		objects["720p/1.ts"] = data
		mu.Unlock()
		segments := []playbackSegment{{key: "playback/v1/abc/1/720p/0.ts"}}
		if err := checkPlaybackSegments(ctx, store, segments, IMSOutput{Width: 360, Height: 640}); !errors.Is(err, errPlaybackOutput) {
			t.Fatal("accepted landscape frames for a portrait rendition")
		}
		if err := step(); err != nil {
			t.Fatal(err)
		}
		if err := step(); err != nil {
			t.Fatalf("replay with existing immutable manifest: %v", err)
		}
		var inventory map[string]int64
		if json.Unmarshal([]byte(job.Inventory), &inventory) != nil || len(inventory) != 6 || job.Status != model.PlaybackReady ||
			job.HLSUrl != "https://edge.example/prefix/playback/v1/abc/1/master.m3u8" || client.count != 2 {
			t.Fatalf("incomplete write: %+v", job)
		}
		mu.Lock()
		defer mu.Unlock()
		if !bytes.Contains(objects["master.m3u8"], []byte("720p/stream.m3u8")) || !bytes.Contains(objects["720p/stream.m3u8"], []byte("1.ts")) {
			t.Fatal("missing HLS paths")
		}
	})
}
