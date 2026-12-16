package service

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"easytv-api/model"
)

func TestMediaSlotRotationAndDrain(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	order := []int{}
	var claims []mediaClaim
	for i := 0; i < 3; i++ {
		claims = append(claims, func() func() {
			if len(order) == 4 {
				cancel()
			}
			return func() { order = append(order, i) }
		})
	}
	serveMediaSlot(ctx, claims, 0, time.Millisecond)
	if !slices.Equal(order, []int{0, 1, 2, 0, 1}) {
		t.Fatalf("queued work was starved or interrupted: %v", order)
	}
}
func TestMediaSlotIdleShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		serveMediaSlot(ctx, []mediaClaim{func() func() { cancel(); return nil }}, 0, time.Hour)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("slot did not exit")
	}
}
func TestMediaCommandBudget(t *testing.T) {
	args := strings.Join(mediaCommandArgs([]string{"-y", "-i", "a", "-i", "b", "-c:v", "libx264", "out.mp4"}), " ")
	if strings.Count(args, "-threads 1") != 3 || !strings.HasSuffix(args, "-threads 1 out.mp4") || !strings.Contains(args, "-filter_complex_threads 1") {
		t.Fatal(args)
	}
}

func TestMediaTrimRangeValidation(t *testing.T) {
	good := []mediaCutRange{{2, 4}, {0, 3}}
	got, err := parseTrimRanges(map[string]any{"ranges": good}, 4)
	if err != nil || !slices.Equal(good, got) {
		t.Fatal(got, err)
	}
	for _, bad := range []any{nil, "bad", []mediaCutRange{}, []mediaCutRange{{-1, 1}}, []mediaCutRange{{2, 2.1}}, []mediaCutRange{{0, 4.3}}, make([]mediaCutRange, 33)} {
		if _, err := parseTrimRanges(map[string]any{"ranges": bad}, 4); err == nil {
			t.Fatalf("invalid input accepted: %v", bad)
		}
	}
	if FindMediaAction("trim_ranges") == nil {
		t.Fatal("missing media action")
	}
}

func TestMediaTrimRangesNative(t *testing.T) {
	if !FFmpegAvailable() || !FFprobeAvailable() {
		t.Skip("requires native FFmpeg and FFprobe")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	dir := t.TempDir()
	path := filepath.Join(dir, "input.mp4")
	if out, err := RunFFmpeg(ctx, "-y", "-f", "lavfi", "-i", "color=c=blue:s=320x240:d=4", "-f", "lavfi", "-i", "sine=duration=4", "-c:v", "libx264", "-c:a", "aac", path); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	n := 0
	parts, err := mediaTrimRanges(ctx, dir, &model.Asset{Type: model.AssetTypeVideo, Name: "input"}, path, map[string]any{"ranges": []mediaCutRange{{2, 4}, {0, 1}}}, func(i, total int) { n = i })
	if err != nil || n != 2 || len(parts) != 2 || parts[0].Duration < 1.9 || parts[1].Duration > 1.1 || parts[0].Path == parts[1].Path {
		t.Fatalf("%+v %v", parts, err)
	}
	for _, p := range parts {
		if _, _, _, audio := ProbeMediaInfo(ctx, p.Path); !audio {
			t.Fatal("missing audio")
		}
	}
}
