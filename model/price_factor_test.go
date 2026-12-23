package model

import (
	"math"
	"testing"
)

func TestChargeFactor(t *testing.T) {
	price := &ModelPrice{PriceFactors: `{"resolution":{"720P":1,"1080P":1.5},"video_input_ratio":1.2}`}
	if got := price.ChargeFactor("720p", 4, false, 0); got != 1 {
		t.Fatalf("720p = %v", got)
	}
	if got := price.ChargeFactor("1080P", 4, false, 0); got != 1.5 {
		t.Fatalf("1080p = %v", got)
	}
	if got := price.ChargeFactor("1080p", 4, true, 0); math.Abs(got-1.8) > 1e-9 {
		t.Fatalf("1080p with video = %v", got)
	}
	if got := price.ChargeFactor("480P", 4, false, 0); got != 1 {
		t.Fatalf("unknown tier stays 1, got %v", got)
	}
	if got := (&ModelPrice{}).ChargeFactor("1080P", 4, true, 9); got != 1 {
		t.Fatalf("empty factors = %v", got)
	}
	timed := &ModelPrice{PriceFactors: `{"resolution":{"720P":1},"video_input":{"720P":0.608696},"video_input_add_seconds":5}`}
	if got := timed.ChargeFactor("720P", 5, true, 30); math.Abs(got-1.217392) > 1e-6 {
		t.Fatalf("timed video input = %v", got)
	}
	wan := &ModelPrice{Model: "wan3.0-video", PriceFactors: `{"resolution":{"1080P":2,"480P":0.5,"720P":1}}`}
	if got := wan.ChargeFactor("480P", 3, false, 5); got != 0.5 {
		t.Fatalf("wan without video = %v", got)
	}
	// 3 秒成片 + 5 秒参考，480P：0.5 × (3+5)/3
	if got := wan.ChargeFactor("480P", 3, true, 5); math.Abs(got-0.5*8/3) > 1e-9 {
		t.Fatalf("wan with reference seconds = %v", got)
	}
	flagged := &ModelPrice{PriceFactors: `{"resolution":{"720P":1},"video_input_bill_seconds":true}`}
	if got := flagged.ChargeFactor("720P", 3, true, 5); math.Abs(got-8.0/3) > 1e-9 {
		t.Fatalf("flagged reference seconds = %v", got)
	}
}

func TestScalePoints(t *testing.T) {
	if got := ScalePoints(22, 1); got != 22 {
		t.Fatalf("identity = %d", got)
	}
	if got := ScalePoints(22, 1.5); got != 33 {
		t.Fatalf("1.5 = %d", got)
	}
	if got := ScalePoints(38, 1.108393); got != 43 {
		t.Fatalf("ceil = %d", got)
	}
	if got := ScalePoints(0, 2); got != 0 {
		t.Fatalf("zero = %d", got)
	}
}

// TestImageChargeFactor 图片输出尺寸档 + 输入图数量倍率（加法而非连乘）。
func TestImageChargeFactor(t *testing.T) {
	p := &ModelPrice{PriceFactors: `{"image_input_ratio":0.08,"image_output_tier":{"1K":1,"2K":2}}`}
	if got := p.ImageChargeFactor("1K", 0); got != 1 {
		t.Fatalf("1K no input = %v", got)
	}
	if got := p.ImageChargeFactor("2K", 0); got != 2 {
		t.Fatalf("2K = %v", got)
	}
	if got := p.ImageChargeFactor("1K", 2); math.Abs(got-1.16) > 1e-9 {
		t.Fatalf("1K + 2 inputs = %v", got)
	}
	if got := p.ImageChargeFactor("2048x2048", 1); math.Abs(got-2.08) > 1e-9 {
		t.Fatalf("2K size + 1 input = %v", got)
	}
	if got := (&ModelPrice{}).ImageChargeFactor("2K", 3); got != 1 {
		t.Fatalf("empty = %v", got)
	}
}

// TestChargeFactorForTaskMedia 参考图与输出音频倍率。
func TestChargeFactorForTaskMedia(t *testing.T) {
	p := &ModelPrice{PriceFactors: `{"resolution":{"720P":1},"reference_image_ratio":1.1,"audio_output_ratio":1.333333}`}
	if got := p.ChargeFactorForTask("720P", 5, false, 0, true, false); math.Abs(got-1.1) > 1e-9 {
		t.Fatalf("reference image = %v", got)
	}
	if got := p.ChargeFactorForTask("720P", 5, false, 0, false, true); math.Abs(got-1.333333) > 1e-6 {
		t.Fatalf("audio output = %v", got)
	}
	if got := p.ChargeFactorForTask("720P", 5, false, 0, true, true); math.Abs(got-1.1*1.333333) > 1e-6 {
		t.Fatalf("both = %v", got)
	}
}

func TestNormalizePriceImageTier(t *testing.T) {
	cases := map[string]string{"1k": "1K", "2k": "2K", "1024x1024": "1K", "2048*2048": "2K", "": "1K", "4k": "4K", "3840x2160": "4K", "512x512": "0.5K"}
	for in, want := range cases {
		if got := NormalizePriceImageTier(in, 0, 0); got != want {
			t.Fatalf("%q = %q, want %q", in, got, want)
		}
	}
	if got := NormalizePriceImageTier("", 2048, 2048); got != "2K" {
		t.Fatalf("width/height 2K = %q", got)
	}
}
