package service

import (
	"easytv-api/model"
	"slices"
	"strings"
	"testing"
)

func TestVideoOptions(t *testing.T) {
	price := &model.ModelPrice{Type: "video", Model: "any-model", Resolutions: "480P,768P", PriceFactors: `{"resolution":{"480P":1,"768P":1.515152}}`}
	spec := &VideoRequestSpec{Resolutions: []string{"2K", "768P"}, DefaultResolution: "2K", MinDuration: 4, MaxDuration: 30}
	o := ResolveVideoOptions(price, spec)
	if !slices.Equal(o.Resolutions, []string{"480P", "768P"}) || o.DefaultResolution != "480P" || len(o.Durations) != 27 || o.SmartSeconds != 15 {
		t.Fatal(o)
	}
	for _, res := range []string{"480P", "768p", "", "2K"} {
		got, err := o.billResolution(price.Model, res, "")
		if (res == "2K") != (err != nil) || res == "" && got != "480P" {
			t.Fatal(res, got, err)
		}
	}
	if _, err := o.billResolution(price.Model, "", "1920x1080"); err == nil {
		t.Fatal("size 绕过分辨率校验")
	}
	prev := VideoRequestSpecOf
	defer func() { VideoRequestSpecOf = prev }()
	VideoRequestSpecOf = func(string) *VideoRequestSpec { return spec }
	for _, params := range []string{`{"duration":5}`, `{"resolution":"480P"}`, `{"resolution":"2K"}`} {
		task := &model.GenerationTask{Type: "video", Model: price.Model, Params: params}
		err := checkVideoRequest(task, false, price)
		if (err != nil) != strings.Contains(params, "2K") || err == nil && !strings.Contains(task.Params, "480P") {
			t.Fatal(task.Params, err)
		}
	}
	if spec.Resolutions[0] != "2K" {
		t.Fatal("修改了共享缓存")
	}
	price.Resolutions = ""
	if got := ResolveVideoOptions(price, spec); !slices.Equal(got.Resolutions, []string{"480P", "768P"}) || got.DefaultResolution != "480P" {
		t.Fatal(got)
	}
	price.Resolutions = "1080P"
	if !ResolveVideoOptions(price, spec).Conflict {
		t.Fatal("无有效分档时必须停止报价")
	}
	price.PriceFactors = `{"manual":true,"resolution":{"720P":1,"1080P":2}}`
	price.Resolutions = "480P,720P,1080P"
	price.Durations = "3,5,24"
	if got := ResolveVideoOptions(price, spec); len(got.Resolutions) != 3 || !slices.Equal(got.Durations, []int{5, 24}) || got.SmartSeconds != 24 {
		t.Fatal(got)
	}
}

func TestWanVideoDurationLimits(t *testing.T) {
	const legacy = "2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24"
	p := &model.ModelPrice{Model: "wan3.0-video", Type: "video", Unit: "second", PointsPerUnit: 8, Durations: legacy}
	display := *p
	display.FillEffective(1000)
	if display.Durations != legacy+",25,26,27,28,29,30" || p.Durations != legacy {
		t.Fatal(display.Durations, p.Durations)
	}
	for _, other := range []model.ModelPrice{
		{Model: "wan3.0-video-prime", Type: "video", Durations: legacy},
		{Model: p.Model, Type: "video", Durations: "5,10,15"},
	} {
		if other.EffectiveDurationList() != other.Durations {
			t.Fatal(other.Model, other.Durations)
		}
	}
	spec := &VideoRequestSpec{MinDuration: 2, MaxDuration: 30, CombinedLimit: 30}
	prev := VideoRequestSpecOf
	defer func() { VideoRequestSpecOf = prev }()
	VideoRequestSpecOf = func(string) *VideoRequestSpec { return spec }
	options := currentVideoOptions(p)
	if len(options.Durations) != 29 || options.SmartSeconds != 30 {
		t.Fatal(options)
	}
	for raw, want := range map[string]int{
		`{"duration":1}`: 0, `{"duration":2}`: 16, `{"duration":25}`: 200,
		`{"duration":30}`: 240, `{"duration":31}`: 0, `{"duration":-1}`: 240,
	} {
		points, _, err := estimateAtPrice(p, raw, "", false)
		if (err != nil) != (want == 0) || points != want || (CheckModelDuration(p, raw) != nil) != (want == 0) {
			t.Fatalf("%s: got %d, %v, want %d", raw, points, err, want)
		}
	}
	load := func(int) (*model.Asset, error) { return &model.Asset{Duration: 5}, nil }
	for _, seconds := range []int{25, 26, 30} {
		err := spec.check(p.Model, map[string]any{"duration": seconds}, []BatchInput{{Role: "reference_video", AssetId: 1}}, false, load)
		if (err == nil) != (seconds == 25) {
			t.Fatalf("5 + %d: %v", seconds, err)
		}
	}
}

func TestPlanLayerPrices(t *testing.T) {
	prev := ImageSizeResolver
	defer func() { ImageSizeResolver = prev }()
	ImageSizeResolver = func(_, _, clarity string) string { return clarity }
	image := &model.ModelPrice{Type: "image", Model: "qwen-image-3.0-pro", Unit: "image", PointsPerUnit: 6, PriceFactors: `{"image_output_tier":{"1K":1,"2K":2.000027},"image_input_ratio":0.080014}`}
	video := &model.ModelPrice{Type: "video", Model: "test", Unit: "second", PointsPerUnit: 12, Durations: "4,5,6,7", Resolutions: "480P,720P", PriceFactors: `{"resolution":{"480P":0.444792,"720P":1},"reference_image_add_seconds":0.041667}`}
	audio := &model.ModelPrice{Type: "audio", Model: "voice", Unit: "second", PointsPerUnit: 1}
	plan := &model.Plan{Characters: []model.PlanCharacter{{Key: "a"}, {Key: "b"}, {Key: "c"}, {Key: "d"}},
		Shots: []model.PlanShot{{Seconds: 3, Characters: []string{"a", "b", "c", "d"}, Dialogue: []model.PlanLine{{Text: "1234"}, {Text: "5678"}}}}}
	var got PlanEstimate
	estimatePlanLayers(&got, plan, image, video, audio, false)
	if got.Characters != 52 || got.ShotsImage != 14 || got.ShotsVideo != 49 || got.Voice != 3 {
		t.Fatal(got)
	}
}
