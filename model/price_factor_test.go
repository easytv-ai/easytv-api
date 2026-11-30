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
