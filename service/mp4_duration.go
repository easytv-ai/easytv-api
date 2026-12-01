package service

import (
	"encoding/binary"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// mp4DurationSeconds 从 MP4 的 mvhd 读容器时长（秒）。没有完整的 mvhd 时返回 0。
// 末帧截取在没有 ffprobe 时靠它知道该截哪一毫秒；截到片长外面时，OSS 会退回片头关键帧。
func mp4DurationSeconds(data []byte) float64 {
	return mp4Walk(data, 0, len(data), false)
}

func mp4Walk(data []byte, start, end int, inMoov bool) float64 {
	for off := start; off+8 <= end; {
		size := int(binary.BigEndian.Uint32(data[off : off+4]))
		typ := string(data[off+4 : off+8])
		header := 8
		if size == 1 {
			if off+16 > end {
				return 0
			}
			size = int(binary.BigEndian.Uint64(data[off+8 : off+16]))
			header = 16
		}
		if size < header || off+size > end {
			return 0
		}
		payload := off + header
		switch typ {
		case "mvhd":
			if inMoov {
				if sec := mvhdSeconds(data[payload : off+size]); sec > 0 {
					return sec
				}
			}
		case "moov":
			if sec := mp4Walk(data, payload, off+size, true); sec > 0 {
				return sec
			}
		}
		off += size
	}
	return 0
}

func mvhdSeconds(p []byte) float64 {
	if len(p) < 4 {
		return 0
	}
	var scale uint32
	var ticks float64
	switch p[0] {
	case 0:
		if len(p) < 20 {
			return 0
		}
		scale = binary.BigEndian.Uint32(p[12:16])
		ticks = float64(binary.BigEndian.Uint32(p[16:20]))
	case 1:
		if len(p) < 32 {
			return 0
		}
		scale = binary.BigEndian.Uint32(p[20:24])
		ticks = float64(binary.BigEndian.Uint64(p[24:32]))
	default:
		return 0
	}
	if scale == 0 {
		return 0
	}
	return ticks / float64(scale)
}

// mediaDurationFallback ffprobe 不可用时，从本地文件或 HTTP 上的 MP4 读 mvhd。
func mediaDurationFallback(src string) float64 {
	if strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "https://") {
		return httpMP4Duration(src)
	}
	f, err := os.Open(src)
	if err != nil {
		return 0
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 32<<20))
	if err != nil || len(data) == 0 {
		return 0
	}
	return mp4DurationSeconds(data)
}

func httpMP4Duration(raw string) float64 {
	req, err := http.NewRequest(http.MethodGet, raw, nil)
	if err != nil {
		return 0
	}
	res, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return 0
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return 0
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 32<<20))
	if err != nil || len(data) == 0 {
		return 0
	}
	return mp4DurationSeconds(data)
}
