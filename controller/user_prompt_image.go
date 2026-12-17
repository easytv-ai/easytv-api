package controller

import (
	"bytes"
	"encoding/base64"
	"errors"
	"image"
	"image/jpeg"
	"strings"

	"easytv-api/model"
	"easytv-api/service"
)

const promptImagePrefix = "data:image/jpeg;base64,"
const promptImageMax = 768 << 10

var errPromptImage = errors.New("请上传有效图片，单张压缩后不能超过 768 KB，长边不能超过 2048 像素")

// 客户端将选中的图片缩放成 JPEG。服务端在分配像素内存前检查尺寸，并重新编码，去掉定位信息等元数据。
func decodePromptImage(value string) ([]byte, image.Image, error) {
	encoded, ok := strings.CutPrefix(value, promptImagePrefix)
	if !ok || len(encoded) > base64.StdEncoding.EncodedLen(promptImageMax) {
		return nil, nil, errPromptImage
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, nil, errPromptImage
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(raw))
	if err != nil || cfg.Width <= 0 || cfg.Width > 2048 || cfg.Height <= 0 || cfg.Height > 2048 {
		return nil, nil, errPromptImage
	}
	img, err := jpeg.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, nil, errPromptImage
	}
	var out bytes.Buffer
	if err = jpeg.Encode(&out, img, &jpeg.Options{Quality: 88}); err != nil || out.Len() > 1<<20 {
		return nil, nil, errPromptImage
	}
	return out.Bytes(), img, nil
}

func promptThumbnail(img image.Image) ([]byte, error) {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	const edge = 320
	if longest := max(w, h); longest > edge {
		tw, th := max(1, w*edge/longest), max(1, h*edge/longest)
		small := image.NewRGBA(image.Rect(0, 0, tw, th))
		for y := range th {
			for x := range tw {
				small.Set(x, y, img.At(x*w/tw, y*h/th))
			}
		}
		img = small
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: 76}); err != nil {
		return nil, errPromptImage
	}
	return out.Bytes(), nil
}

// 不接受任意外链。另存只引用该公共条目已上架的对应图片，服务端不代用户抓取远端文件。
func setPersonalPromptImages(p *model.UserPrompt, from int, cover, result *string) error {
	var source model.Prompt
	if from != 0 {
		if from < 0 || p.Id != 0 {
			return errors.New("无效的提示词来源")
		}
		public, err := model.GetPromptById(from)
		if err != nil || public.Status != model.PromptStatusOn {
			return errors.New("提示词不存在或已下架")
		}
		source = *public
	}
	if cover == nil && result == nil {
		return nil
	}
	previous := p.ImageBytes
	var thumb image.Image
	for _, slot := range []struct {
		value  *string
		public string
		link   *string
		data   *[]byte
	}{
		{cover, source.CoverUrl, &p.CoverUrl, &p.CoverImage},
		{result, source.ResultUrl, &p.ResultUrl, &p.ResultImage},
	} {
		if slot.value == nil {
			continue
		}
		value := strings.TrimSpace(*slot.value)
		switch {
		case value == "":
			*slot.data, *slot.link = nil, ""
		case value == slot.public || value == *slot.link:
			if !strings.HasPrefix(value, "/upload/") && !strings.HasPrefix(value, "https://") && !strings.HasPrefix(value, "http://") {
				return errPromptImage
			}
			*slot.data, *slot.link = nil, value
		default:
			data, img, err := decodePromptImage(value)
			if err != nil {
				return err
			}
			*slot.data, *slot.link = data, ""
			if slot.value == cover || (len(p.CoverImage) == 0 && p.CoverUrl == "") {
				thumb = img
			}
		}
	}
	// 删除封面时，未改动的效果图接替封面。仅修改效果图时保留原有封面缩略图。
	if cover != nil {
		p.Thumbnail = nil
	}
	if p.CoverUrl == "" && len(p.CoverImage) == 0 {
		p.Thumbnail = nil
		if len(p.ResultImage) > 0 && thumb == nil {
			var err error
			thumb, err = jpeg.Decode(bytes.NewReader(p.ResultImage))
			if err != nil {
				return errPromptImage
			}
		}
	}
	if thumb != nil {
		var err error
		if p.Thumbnail, err = promptThumbnail(thumb); err != nil {
			return err
		}
	}
	p.ImageBytes = int64(len(p.CoverImage) + len(p.ResultImage) + len(p.Thumbnail))
	if delta := p.ImageBytes - previous; delta > 0 {
		return service.CheckStorage(p.UserId, 0, delta)
	}
	return nil
}
