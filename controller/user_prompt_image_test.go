package controller

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/jpeg"
	"strings"
	"testing"

	"easytv-api/model"
)

func TestPrivatePromptImageLifecycle(t *testing.T) {
	var src bytes.Buffer
	if err := jpeg.Encode(&src, image.NewRGBA(image.Rect(0, 0, 640, 480)), nil); err != nil {
		t.Fatal(err)
	}
	value := promptImagePrefix + base64.StdEncoding.EncodeToString(src.Bytes())
	// 用比新图更大的旧图额度模拟替换，不依赖数据库。
	p := &model.UserPrompt{Id: 1, UserId: 8, ImageBytes: 3 << 20, CoverUrl: "/upload/old.jpg", ResultUrl: "/upload/old.jpg"}
	if err := setPersonalPromptImages(p, 0, &value, &value); err != nil {
		t.Fatal(err)
	}
	if p.CoverUrl != "" || p.ResultUrl != "" || len(p.CoverImage) == 0 || len(p.ResultImage) == 0 || len(p.Thumbnail) == 0 {
		t.Fatal("unexpected public links or missing private images")
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(p.Thumbnail))
	if err != nil || cfg.Width != 320 || cfg.Height != 240 {
		t.Fatal("bad thumbnail")
	}
	if err := setPersonalPromptImages(p, 0, nil, nil); err != nil || len(p.CoverImage) == 0 {
		t.Fatal("text edit lost images")
	}
	empty := ""
	if err := setPersonalPromptImages(p, 0, &empty, nil); err != nil || len(p.CoverImage) != 0 || len(p.Thumbnail) == 0 || len(p.ResultImage) == 0 {
		t.Fatal("missing result fallback")
	}
	if err := setPersonalPromptImages(p, 0, nil, &empty); err != nil || p.ImageBytes != 0 || len(p.Thumbnail) != 0 {
		t.Fatal("old thumbnail retained")
	}
}

func TestPrivatePromptImageRejectsInvalidData(t *testing.T) {
	var large bytes.Buffer
	if err := jpeg.Encode(&large, image.NewRGBA(image.Rect(0, 0, 2049, 1)), nil); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		"javascript:bad", "/upload/1.png", "https://untrusted.invalid/a.jpg",
		promptImagePrefix + strings.Repeat("A", base64.StdEncoding.EncodedLen(promptImageMax)+1),
		promptImagePrefix + base64.StdEncoding.EncodeToString(large.Bytes()),
	} {
		if err := setPersonalPromptImages(&model.UserPrompt{}, 0, &raw, nil); err == nil {
			t.Fatal("accepted invalid image")
		}
	}
}
