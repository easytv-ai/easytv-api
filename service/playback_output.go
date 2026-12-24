package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"sync"

	"easytv-api/model"
)

var errPlaybackOutput = errors.New("播放文件尚未通过校验")

const maxManifestBytes = 1 << 20

// 只接受未加密的独立 TS 点播分片。输出重新生成相对路径，确保 CDN 域名切换后
// 不会被绝对地址绕过，也不把上游清单中的任意 URL 传给播放器或 FFmpeg。
type playbackSegment struct {
	key     string
	seconds float64
	size    int64
}

func parsePlaybackList(s *OSSStorage, key string, data []byte) ([]playbackSegment, float64, error) {
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) < 4 || strings.TrimSpace(lines[0]) != "#EXTM3U" || strings.TrimSpace(lines[len(lines)-1]) != "#EXT-X-ENDLIST" {
		return nil, 0, errPlaybackOutput
	}
	dir := path.Dir(key) + "/"
	var segments []playbackSegment
	var duration, total float64
	seen := make(map[string]bool)
	for _, raw := range lines[1 : len(lines)-1] {
		line := strings.TrimSpace(raw)
		switch {
		// IMS 的 HLS v3 清单可能带有旧版缓存提示，重建播放清单时无需保留。
		case line == "#EXT-X-ALLOW-CACHE:YES", line == "#EXT-X-ALLOW-CACHE:NO":
			continue
		case line == "", strings.HasPrefix(line, "#EXT-X-VERSION:"), strings.HasPrefix(line, "#EXT-X-TARGETDURATION:"), strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"), line == "#EXT-X-INDEPENDENT-SEGMENTS", line == "#EXT-X-PLAYLIST-TYPE:VOD":
			continue
		case strings.HasPrefix(line, "#EXTINF:"):
			if duration != 0 {
				return nil, 0, errPlaybackOutput
			}
			value, _, _ := strings.Cut(strings.TrimPrefix(line, "#EXTINF:"), ",")
			d, err := strconv.ParseFloat(value, 64)
			if err != nil || !(d > 0 && d <= 120) {
				return nil, 0, errPlaybackOutput
			}
			duration = d
		case strings.HasPrefix(line, "#"):
			return nil, 0, errPlaybackOutput
		default:
			for _, prefix := range []string{s.BaseUrl + "/" + s.objectKey(dir), "https://" + s.Bucket + "." + s.Endpoint + "/" + s.objectKey(dir), "/" + s.objectKey(dir), "./"} {
				if strings.HasPrefix(line, prefix) {
					line = strings.TrimPrefix(line, prefix)
					break
				}
			}
			if duration == 0 || len(segments) >= 10000 || seen[line] || !videoPrefixPattern.MatchString(line) ||
				!isSafeKey(line) || path.Base(line) != line || !strings.HasSuffix(line, ".ts") {
				return nil, 0, errPlaybackOutput
			}
			seen[line] = true
			segments = append(segments, playbackSegment{key: dir + line, seconds: duration})
			total += duration
			duration = 0
		}
	}
	if len(segments) == 0 || duration != 0 {
		return nil, 0, errPlaybackOutput
	}
	return segments, total, nil
}

func playbackRequest(ctx context.Context, s *OSSStorage, key, method string, body []byte, limit int64) (*http.Response, error) {
	if !isSafeKey(key) || !strings.HasPrefix(key, "playback/") {
		return nil, errPlaybackOutput
	}
	req, err := http.NewRequestWithContext(ctx, method, s.objectURL(key), bytes.NewReader(body))
	if err != nil {
		return nil, errPlaybackOutput
	}
	headers := map[string]string{}
	if method == http.MethodPut {
		req.Header.Set("Content-Type", "application/vnd.apple.mpegurl")
		headers["x-oss-forbid-overwrite"] = "true"
		if s.PublicRead {
			headers["x-oss-object-acl"] = "public-read"
		}
	} else if limit > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", limit-1))
	}
	if err := s.signVideoRequest(req, headers, key); err != nil {
		return nil, errPlaybackOutput
	}
	client := *s.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := client.Do(req)
	if err != nil {
		return nil, errPlaybackTransient
	}
	if res.StatusCode == http.StatusRequestTimeout || res.StatusCode == http.StatusTooManyRequests || res.StatusCode >= 500 {
		res.Body.Close()
		return nil, errPlaybackTransient
	}
	return res, nil
}

func playbackRead(ctx context.Context, s *OSSStorage, key string, limit int64) ([]byte, error) {
	res, err := playbackRequest(ctx, s, key, http.MethodGet, nil, limit)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusPartialContent {
		return nil, errPlaybackOutput
	}
	if limit == 0 {
		limit = maxManifestBytes + 1
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, limit))
	if err != nil {
		return nil, errPlaybackTransient
	}
	if len(data) == 0 || limit == maxManifestBytes+1 && len(data) > maxManifestBytes {
		return nil, errPlaybackOutput
	}
	return data, nil
}

func playbackSize(ctx context.Context, s *OSSStorage, key string) (int64, error) {
	res, err := playbackRequest(ctx, s, key, http.MethodHead, nil, 0)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || res.ContentLength <= 0 {
		return 0, errPlaybackOutput
	}
	return res.ContentLength, nil
}

// 写入后因超时重试时只接受逐字节一致的已有清单，不允许覆盖其他播放版本。
func putPlaybackList(ctx context.Context, s *OSSStorage, key string, body []byte) error {
	res, err := playbackRequest(ctx, s, key, http.MethodPut, body, 0)
	if err != nil {
		return err
	}
	res.Body.Close()
	if res.StatusCode == http.StatusOK {
		return nil
	}
	if res.StatusCode == http.StatusConflict {
		old, err := playbackRead(ctx, s, key, 0)
		if err != nil {
			return err
		}
		if bytes.Equal(old, body) {
			return nil
		}
	}
	return errPlaybackOutput
}

func checkPlaybackSegments(ctx context.Context, s *OSSStorage, segments []playbackSegment, expected IMSOutput) error {
	if len(segments) == 0 {
		return errPlaybackOutput
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	// 有界并发，分片数不决定协程数。每个下标仅由一个协程写入。
	var wg sync.WaitGroup
	const workers = 6
	for slot := 0; slot < min(len(segments), workers); slot++ {
		wg.Add(1)
		go func(start int) {
			defer wg.Done()
			for i := start; i < len(segments); i += workers {
				size, err := playbackSize(ctx, s, segments[i].key)
				if err != nil {
					cancel(err)
					return
				}
				segments[i].size = size
			}
		}(slot)
	}
	// 首尾抽帧与分片 HEAD 重叠，每次只解一路视频。只传 key，避免读写同一条 size。
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := checkPlaybackFrame(ctx, s, segments[0].key, expected); err != nil {
			cancel(err)
		} else if len(segments) > 1 {
			if err := checkPlaybackFrame(ctx, s, segments[len(segments)-1].key, expected); err != nil {
				cancel(err)
			}
		}
	}()
	wg.Wait()
	return context.Cause(ctx)
}

func checkPlaybackFrame(ctx context.Context, s *OSSStorage, key string, expected IMSOutput) error {
	// 4K 约 20 Mbps，6 秒的 TS 通常超过 8 MiB。按两倍目标分片长度留余量，限制回源内存。
	limit := max(int64(8<<20), int64(expected.Bitrate+96)*1000*6*2/8)
	data, err := playbackRead(ctx, s, key, limit)
	if err != nil {
		return err
	}
	// 只看显示比例无法区分非方形像素拉伸与真实高清码流。复用首尾分片，不额外回源。
	probe := exec.CommandContext(ctx, FFprobeBin(), "-v", "error", "-protocol_whitelist", "pipe", "-f", "mpegts",
		"-select_streams", "v:0", "-show_entries", "stream=codec_type,width,height", "-of", "json", "pipe:0")
	probe.Stdin = bytes.NewReader(data)
	info, err := probe.Output()
	if err != nil {
		return errPlaybackOutput
	}
	if _, w, h, _ := parseMediaInfo(info); w != expected.Width || h != expected.Height {
		return errPlaybackOutput
	}
	cmd := exec.CommandContext(ctx, FFmpegBin(), "-v", "error", "-nostdin", "-threads", "1", "-protocol_whitelist", "pipe",
		"-f", "mpegts", "-i", "pipe:0", "-map", "0:v:0", "-frames:v", "1", "-vf", "scale=2:2", "-pix_fmt", "gray", "-f", "rawvideo", "pipe:1")
	cmd.Stdin = bytes.NewReader(data)
	if frame, err := cmd.Output(); err != nil || len(frame) != 4 {
		return errPlaybackOutput
	}
	return nil
}

func playbackVariant(segments []playbackSegment) ([]byte, int) {
	var maxSeconds, peak float64
	for _, seg := range segments {
		maxSeconds = max(maxSeconds, seg.seconds)
		peak = max(peak, float64(seg.size)*8/seg.seconds)
	}
	var body bytes.Buffer
	fmt.Fprintf(&body, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:%.0f\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n", math.Ceil(maxSeconds))
	for _, seg := range segments {
		fmt.Fprintf(&body, "#EXTINF:%.6f,\n%s\n", seg.seconds, path.Base(seg.key))
	}
	body.WriteString("#EXT-X-ENDLIST\n")
	return body.Bytes(), int(math.Ceil(peak))
}

func verifyPlayback(ctx context.Context, s *OSSStorage, j *model.PlaybackJob, outputs []IMSOutput) error {
	if len(outputs) < 2 {
		return errPlaybackOutput
	}
	preview := outputs[0].Key
	size, err := playbackSize(ctx, s, preview)
	if err != nil {
		return err
	}
	header, err := playbackRead(ctx, s, preview, 32)
	if err != nil {
		return err
	}
	if len(header) < 12 || string(header[4:8]) != "ftyp" {
		return errPlaybackOutput
	}
	inventory := map[string]int64{preview: size}
	root := path.Dir(preview) + "/"
	var master bytes.Buffer
	master.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n")
	duration := j.Duration
	for _, out := range outputs[1:] {
		raw, err := playbackRead(ctx, s, out.Key, 0)
		if err != nil {
			return err
		}
		segments, total, err := parsePlaybackList(s, out.Key, raw)
		if err != nil || duration > 0 && math.Abs(total-duration) > max(1.0, duration*0.005) {
			return errPlaybackOutput
		}
		duration = total
		if err := checkPlaybackSegments(ctx, s, segments, out); err != nil {
			return err
		}
		inventory[out.Key] = int64(len(raw))
		for _, seg := range segments {
			inventory[seg.key] = seg.size
		}
		key := path.Dir(out.Key) + "/stream.m3u8"
		body, peak := playbackVariant(segments)
		if err := putPlaybackList(ctx, s, key, body); err != nil {
			return err
		}
		inventory[key] = int64(len(body))
		fmt.Fprintf(&master, "#EXT-X-STREAM-INF:BANDWIDTH=%d,RESOLUTION=%dx%d\n%s\n", peak, out.Width, out.Height, strings.TrimPrefix(key, root))
	}
	key := root + "master.m3u8"
	if err := putPlaybackList(ctx, s, key, master.Bytes()); err != nil {
		return err
	}
	inventory[key] = int64(master.Len())
	data, err := json.Marshal(inventory)
	if err != nil {
		return errPlaybackOutput
	}
	j.Inventory, j.Duration = string(data), duration
	j.HLSUrl, j.PreviewUrl = s.BaseUrl+"/"+s.objectKey(key), s.BaseUrl+"/"+s.objectKey(preview)
	return nil
}
