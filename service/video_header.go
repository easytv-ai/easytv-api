package service

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"easytv-api/model"
)

// 只取 ISO BMFF 索引中的少数字段。按 box 大小跳过 mdat，尾置 moov 也不下载媒体数据。
// 对请求数、读取量、box 数和总耗时分别设上限，所有 Range 固定在 HEAD 看到的版本。
type videoHeader struct {
	fetch func(int64, int64) ([]byte, error)
	start int64
	data  []byte
	left  int
	size  int64
}

func (s *OSSStorage) readVideoHeader(ctx context.Context, a *model.Asset, etag string) error {
	if etag == "" || len(etag) > 128 || strings.HasPrefix(etag, "W/") || strings.ContainsAny(etag, "\r\n\"") || a.Size < 12 {
		return errMultipartVideo
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	r := videoHeader{size: a.Size, left: 12}
	r.fetch = func(start, end int64) ([]byte, error) {
		match := "\"" + etag + "\""
		res, err := s.videoRequest(ctx, &model.AssetMultipartUpload{StorageKey: a.StorageKey}, "GET", "", map[string]string{
			"Range": fmt.Sprintf("bytes=%d-%d", start, end), "If-Match": match,
		}, nil)
		if err != nil {
			return nil, err
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusPartialContent || res.Header.Get("Content-Range") != fmt.Sprintf("bytes %d-%d/%d", start, end, a.Size) || res.Header.Get("ETag") != match {
			return nil, errMultipartOSS
		}
		b, err := io.ReadAll(io.LimitReader(res.Body, end-start+2))
		if err != nil || int64(len(b)) != end-start+1 {
			return nil, errMultipartOSS
		}
		return b, nil
	}
	head, err := r.read(0, min(a.Size, 512))
	if err != nil {
		return err
	}
	if !uploadMatchesMediaBytes(head, a.Mime) {
		return errMultipartVideo
	}
	if a.Mime != "video/mp4" && a.Mime != "video/quicktime" {
		return nil
	}
	if string(head[4:8]) != "ftyp" {
		return errMultipartVideo
	}
	return r.movie(a)
}

func (r *videoHeader) read(off, n int64) ([]byte, error) {
	if off < 0 || n < 0 || n > r.size-off {
		return nil, errMultipartVideo
	}
	if off < r.start || off+n > r.start+int64(len(r.data)) {
		if r.left <= 0 {
			return nil, errMultipartVideo
		}
		r.left--
		data, err := r.fetch(off, min(r.size, off+(64<<10))-1)
		if err != nil {
			return nil, err
		}
		r.start, r.data = off, data
	}
	return r.data[off-r.start : off-r.start+n], nil
}

type videoBox struct{ start, end int64 }

func (r *videoHeader) box(parent videoBox, kind string) (videoBox, error) {
	for pos, i := parent.start, 0; pos+8 <= parent.end && i < 128; i++ {
		h, err := r.read(pos, 8)
		if err != nil {
			return videoBox{}, err
		}
		size, header := int64(binary.BigEndian.Uint32(h)), int64(8)
		switch size {
		case 0:
			size = parent.end - pos
		case 1:
			large, err := r.read(pos+8, 8)
			if err != nil {
				return videoBox{}, err
			}
			size, header = int64(binary.BigEndian.Uint64(large)), 16
		}
		if size < header || size > parent.end-pos {
			return videoBox{}, errMultipartVideo
		}
		if string(h[4:]) == kind {
			return videoBox{pos + header, pos + size}, nil
		}
		pos += size
	}
	return videoBox{}, errMultipartVideo
}

func (r *videoHeader) fields(parent videoBox, kind string, n int64) ([]byte, error) {
	box, err := r.box(parent, kind)
	if err != nil {
		return nil, err
	}
	if box.end-box.start < n {
		return nil, errMultipartVideo
	}
	return r.read(box.start, n)
}

func (r *videoHeader) movie(a *model.Asset) error {
	file := videoBox{0, r.size}
	media, err := r.box(file, "mdat")
	if err != nil {
		return err
	}
	if media.end == media.start {
		return errMultipartVideo
	}
	movie, err := r.box(file, "moov")
	if err != nil {
		return err
	}
	mv, err := r.fields(movie, "mvhd", 32)
	if err != nil {
		return err
	}
	u32 := binary.BigEndian.Uint32
	scale, ticks := u32(mv[12:]), uint64(u32(mv[16:]))
	if mv[0] == 1 {
		scale, ticks = u32(mv[20:]), binary.BigEndian.Uint64(mv[24:])
	}
	if mv[0] > 1 || scale == 0 || ticks == 0 || ticks >= uint64(scale)*365*86400 {
		return errMultipartVideo
	}
	for i := 0; i < 16; i++ {
		track, err := r.box(movie, "trak")
		if err != nil {
			return err
		}
		movie.start = track.end
		mdia, err := r.box(track, "mdia")
		if err != nil {
			return err
		}
		h, err := r.fields(mdia, "hdlr", 12)
		if err != nil {
			return err
		}
		if string(h[8:12]) != "vide" {
			continue
		}
		tk, err := r.fields(track, "tkhd", 84)
		if err != nil {
			return err
		}
		if tk[0] == 1 {
			tk, err = r.fields(track, "tkhd", 96)
			if err != nil {
				return err
			}
			tk = tk[12:]
		} else if tk[0] != 0 {
			return errMultipartVideo
		}
		w, hgt := int(u32(tk[76:])>>16), int(u32(tk[80:])>>16)
		if w <= 0 || hgt <= 0 {
			return errMultipartVideo
		}
		if u32(tk[40:]) == 0 && u32(tk[56:]) == 0 && u32(tk[44:]) != 0 && u32(tk[52:]) != 0 {
			w, hgt = hgt, w
		}
		a.Width, a.Height, a.Duration = w, hgt, float64(ticks)/float64(scale)
		return nil
	}
	return errMultipartVideo
}
