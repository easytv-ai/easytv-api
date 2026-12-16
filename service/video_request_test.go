package service

import (
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"strings"
	"testing"

	"easytv-api/model"
)

func TestVideoReferenceDimensions(t *testing.T) {
	var rule VideoMediaRule
	if err := json.Unmarshal([]byte(`{"min_side_length":240,"max_side_length":8000,"max_aspect_ratio":8,"max_size_bytes":5000}`), &rule); err != nil {
		t.Fatal(err)
	}
	spec := VideoRequestSpec{Media: map[string]VideoMediaRule{
		"reference_image": rule, "first_frame": {MinSide: 100}, "last_frame": {MinSide: 300},
	}}
	for _, tc := range []struct {
		role string
		w, h int
		size int64
		want string
	}{
		{"reference", 240, 1920, 5000, ""},
		{"reference_image", 8000, 1000, 1, ""},
		{"character", 720, 239, 1, "短边至少 240"},
		{"reference", 8001, 1920, 1, "长边最多 8000"},
		{"style", 240, 1921, 1, "不能超过 8"},
		{"reference", 800, 600, 5001, "MB"},
		{"image", 200, 120, 1, ""},
		{"last_frame", 299, 600, 1, "尾帧短边至少 300"},
		{"reference", 0, 0, 0, ""},
	} {
		err := spec.check("video", nil, []BatchInput{{Role: tc.role, AssetId: 1}}, false, func(int) (*model.Asset, error) {
			return &model.Asset{Type: model.AssetTypeImage, Width: tc.w, Height: tc.h, Size: tc.size}, nil
		})
		if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%+v got %v", tc, err)
		}
	}
}

func TestReadImageDimensions(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, 128, 256))); err != nil {
		t.Fatal(err)
	}
	if w, h := ReadImageDimensions(&buf); w != 128 || h != 256 {
		t.Fatalf("got %dx%d", w, h)
	}
}

func TestVideoRequestModelLimits(t *testing.T) {
	maxCount := 2
	spec := VideoRequestSpec{Durations: []int{3, 5}, Ratios: []string{"16:9"}, Resolutions: []string{"720p"}, Media: map[string]VideoMediaRule{
		"reference_video": {MaxCount: &maxCount, MinSeconds: 1, MaxSeconds: 6, MaxTotalSeconds: 9, Excludes: []string{"first_frame"}},
		"reference_audio": {MaxSeconds: 3},
		"last_frame":      {Requires: []string{"first_frame"}},
	}}
	load := func(id int) (*model.Asset, error) { return &model.Asset{Duration: float64(id) / 100}, nil }
	video := func(id int) BatchInput { return BatchInput{AssetId: id, Role: "reference_video"} }
	for _, tc := range []struct {
		name   string
		inputs []BatchInput
		valid  bool
	}{
		{"boundary", []BatchInput{video(600), video(300)}, true},
		{"fraction", []BatchInput{video(601)}, false},
		{"min", []BatchInput{video(99)}, false},
		{"sum", []BatchInput{video(600), video(301)}, false},
		{"count", []BatchInput{video(100), video(200), video(300)}, false},
		{"excludes", []BatchInput{video(100), {Role: "image"}}, false},
		{"requires", []BatchInput{{Role: "last_frame"}}, false},
		{"voice", []BatchInput{{Role: "voice", AssetId: 301}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := spec.check("test", map[string]any{"duration": 3, "resolution": "720P", "ratio": "16:9"}, tc.inputs, false, load)
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v err=%v", tc.valid, err)
			}
		})
	}
	for k, v := range map[string]any{"duration": 4, "resolution": "1080p", "aspect_ratio": "9:16"} {
		if spec.check("test", map[string]any{k: v}, nil, false, load) == nil {
			t.Errorf("accepted %s=%v", k, v)
		}
	}
}
