package service

import (
	"io"
	"net/http"

	"easytv-api/model"
)

// UploadMatchesMedia 特殊用途不能只信任表单声明。仅检查允许的媒体容器，不把文件名当作内容凭据。
func UploadMatchesMedia(src io.ReadSeeker, declared string) bool {
	var header [512]byte
	n, err := io.ReadFull(src, header[:])
	if err != nil && err != io.ErrUnexpectedEOF {
		return false
	}
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return false
	}
	data := header[:n]
	kind := model.AssetTypeFromMime(declared)
	actual := model.AssetTypeFromMime(http.DetectContentType(data))
	if n >= 12 && string(data[4:8]) == "ftyp" {
		switch string(data[8:12]) {
		case "avif", "avis", "heic", "heix", "mif1":
			return kind == model.AssetTypeImage
		case "M4A ", "M4B ":
			return kind == model.AssetTypeAudio
		default:
			// 浏览器导出的 MP4 音频和视频共用容器。
			return kind == model.AssetTypeVideo || kind == model.AssetTypeAudio
		}
	}
	if kind == model.AssetTypeAudio && n >= 4 {
		if string(data[:4]) == "fLaC" || data[0] == 0xff && data[1]&0xe0 == 0xe0 && actual != model.AssetTypeImage {
			return true
		}
		if actual == model.AssetTypeVideo && http.DetectContentType(data) == "video/webm" {
			return true
		}
	}
	return (kind == model.AssetTypeImage || kind == model.AssetTypeVideo || kind == model.AssetTypeAudio) && actual == kind
}
