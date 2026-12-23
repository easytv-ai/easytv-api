package service

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
)

// OSSPart 已上传分片（ListParts / CompleteMultipartUpload）。
type OSSPart struct {
	PartNumber int
	ETag       string
	Size       int64
}

type ossInitiateResult struct {
	UploadId string `xml:"UploadId"`
}

type ossListPartsResult struct {
	Parts                []ossListedPart `xml:"Part"`
	IsTruncated          bool            `xml:"IsTruncated"`
	NextPartNumberMarker int             `xml:"NextPartNumberMarker"`
}

type ossListedPart struct {
	PartNumber int    `xml:"PartNumber"`
	ETag       string `xml:"ETag"`
	Size       int64  `xml:"Size"`
}

type ossCompleteMultipart struct {
	XMLName xml.Name          `xml:"CompleteMultipartUpload"`
	Parts   []ossCompletePart `xml:"Part"`
}

type ossCompletePart struct {
	PartNumber int    `xml:"PartNumber"`
	ETag       string `xml:"ETag"`
}

func (s *OSSStorage) contentTypeOf(key, fallback string) string {
	if fallback != "" && fallback != "application/octet-stream" {
		return fallback
	}
	if byExt := mime.TypeByExtension(strings.ToLower(path.Ext(key))); byExt != "" {
		return byExt
	}
	if fallback != "" {
		return fallback
	}
	return "application/octet-stream"
}

func (s *OSSStorage) objectHeaders() map[string]string {
	headers := map[string]string{"x-oss-forbid-overwrite": "true"}
	if s.PublicRead {
		headers["x-oss-object-acl"] = "public-read"
	}
	return headers
}

func (s *OSSStorage) doOSS(method, key, subResource, contentType string, body io.Reader, size int64, ossHeaders, extraHeaders map[string]string) (*http.Response, error) {
	if !isSafeKey(key) {
		return nil, errors.New("invalid storage key")
	}
	if s.KeyId == "" || s.KeySecret == "" {
		return nil, errors.New("OSS_ACCESS_KEY_ID / OSS_ACCESS_KEY_SECRET 未配置")
	}
	u := s.objectURL(key)
	if subResource != "" {
		u += "?" + subResource
	}
	req, err := http.NewRequest(method, u, body)
	if err != nil {
		return nil, err
	}
	if size >= 0 {
		req.ContentLength = size
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	s.signResource(req, ossHeaders, key, subResource)
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	res, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 300 {
		defer res.Body.Close()
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 2048))
		return nil, fmt.Errorf("oss %s %d: %s", method, res.StatusCode, strings.TrimSpace(string(msg)))
	}
	return res, nil
}

// BeginMultipart 创建分片上传，返回 OSS uploadId。
func (s *OSSStorage) BeginMultipart(key, contentType string) (string, error) {
	contentType = s.contentTypeOf(key, contentType)
	res, err := s.doOSS(http.MethodPost, key, "uploads", contentType, nil, 0, s.objectHeaders(), nil)
	if err != nil {
		return "", fmt.Errorf("oss initiate multipart: %w", err)
	}
	defer res.Body.Close()
	var parsed ossInitiateResult
	if err := xml.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&parsed); err != nil || parsed.UploadId == "" {
		return "", errors.New("oss initiate multipart: 未返回 uploadId")
	}
	return parsed.UploadId, nil
}

func partSubResource(uploadId string, partNumber int) string {
	q := url.Values{}
	if partNumber > 0 {
		q.Set("partNumber", strconv.Itoa(partNumber))
	}
	q.Set("uploadId", uploadId)
	return q.Encode()
}

// PresignPart 签发浏览器 PUT 分片的预签名 URL（签名不含 Content-Type，请求体用原始字节）。
func (s *OSSStorage) PresignPart(key, uploadId string, partNumber int, ttl time.Duration) (string, error) {
	if !isSafeKey(key) || uploadId == "" || partNumber < 1 {
		return "", errors.New("invalid multipart part")
	}
	if s.KeyId == "" || s.KeySecret == "" {
		return "", errors.New("OSS_ACCESS_KEY_ID / OSS_ACCESS_KEY_SECRET 未配置")
	}
	if ttl <= 0 {
		ttl = uploadReservationTTL
	}
	expires := time.Now().Add(ttl).Unix()
	sub := partSubResource(uploadId, partNumber)
	stringToSign := "PUT\n\n\n" + strconv.FormatInt(expires, 10) + "\n" + s.canonicalResource(key, sub)
	q := url.Values{}
	q.Set("Expires", strconv.FormatInt(expires, 10))
	q.Set("OSSAccessKeyId", s.KeyId)
	q.Set("Signature", s.hmacSign(stringToSign))
	return s.objectURL(key) + "?" + sub + "&" + q.Encode(), nil
}

// ListParts 列出已上传分片；超过 1000 片时自动翻页。
func (s *OSSStorage) ListParts(key, uploadId string) ([]OSSPart, error) {
	if uploadId == "" {
		return nil, errors.New("missing uploadId")
	}
	var out []OSSPart
	marker := 0
	for {
		q := url.Values{}
		q.Set("uploadId", uploadId)
		if marker > 0 {
			q.Set("part-number-marker", strconv.Itoa(marker))
		}
		sub := q.Encode()
		res, err := s.doOSS(http.MethodGet, key, sub, "", nil, 0, nil, nil)
		if err != nil {
			return nil, fmt.Errorf("oss list parts: %w", err)
		}
		var parsed ossListPartsResult
		decodeErr := xml.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&parsed)
		res.Body.Close()
		if decodeErr != nil {
			return nil, fmt.Errorf("oss list parts xml: %w", decodeErr)
		}
		for _, p := range parsed.Parts {
			out = append(out, OSSPart{PartNumber: p.PartNumber, ETag: strings.TrimSpace(p.ETag), Size: p.Size})
		}
		if !parsed.IsTruncated {
			return out, nil
		}
		if parsed.NextPartNumberMarker <= marker {
			return nil, errors.New("oss list parts: 分页未前进")
		}
		marker = parsed.NextPartNumberMarker
	}
}

// CompleteMultipart 合并分片，返回对外访问 URL。
func (s *OSSStorage) CompleteMultipart(key, uploadId string, parts []OSSPart) (string, error) {
	if len(parts) == 0 {
		return "", errors.New("没有可合并的分片")
	}
	body := ossCompleteMultipart{Parts: make([]ossCompletePart, len(parts))}
	for i, p := range parts {
		etag := strings.TrimSpace(p.ETag)
		if etag != "" && !strings.HasPrefix(etag, `"`) {
			etag = `"` + etag + `"`
		}
		body.Parts[i] = ossCompletePart{PartNumber: p.PartNumber, ETag: etag}
	}
	raw, err := xml.Marshal(body)
	if err != nil {
		return "", err
	}
	payload := []byte(xml.Header + string(raw))
	res, err := s.doOSS(http.MethodPost, key, partSubResource(uploadId, 0), "application/xml", strings.NewReader(string(payload)), int64(len(payload)), nil, nil)
	if err != nil {
		return "", fmt.Errorf("oss complete multipart: %w", err)
	}
	res.Body.Close()
	return s.BaseUrl + "/" + s.objectKey(key), nil
}

// AbortMultipart 取消未完成的分片上传。
func (s *OSSStorage) AbortMultipart(key, uploadId string) error {
	if uploadId == "" {
		return nil
	}
	res, err := s.doOSS(http.MethodDelete, key, partSubResource(uploadId, 0), "", nil, 0, nil, nil)
	if err != nil {
		return fmt.Errorf("oss abort multipart: %w", err)
	}
	res.Body.Close()
	return nil
}

// HeadObject 读取对象大小与 ETag。对象不存在时返回 false。
func (s *OSSStorage) HeadObject(key string) (size int64, etag string, ok bool, err error) {
	res, err := s.doOSS(http.MethodHead, key, "", "", nil, 0, nil, nil)
	if err != nil {
		if strings.Contains(err.Error(), " 404:") {
			return 0, "", false, nil
		}
		return 0, "", false, err
	}
	res.Body.Close()
	size = res.ContentLength
	if size < 0 {
		size, _ = strconv.ParseInt(res.Header.Get("Content-Length"), 10, 64)
	}
	return size, strings.Trim(res.Header.Get("ETag"), `"`), true, nil
}

// ReadObjectPrefix 读取对象开头若干字节，用于核验媒体类型。
func (s *OSSStorage) ReadObjectPrefix(key string, n int) ([]byte, error) {
	if n <= 0 {
		n = 512
	}
	res, err := s.doOSS(http.MethodGet, key, "", "", nil, -1, nil, map[string]string{
		"Range": "bytes=0-" + strconv.Itoa(n-1),
	})
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	return io.ReadAll(io.LimitReader(res.Body, int64(n)))
}

func DirectPartCount(size, partSize int64) int {
	if size <= 0 || partSize <= 0 {
		return 0
	}
	n := int((size + partSize - 1) / partSize)
	if n < 1 {
		return 1
	}
	return n
}
