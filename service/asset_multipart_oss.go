package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"easytv-api/model"
)

const (
	videoPartSize     int64 = 8 << 20
	videoMaxSize      int64 = 2 << 30
	uploadMarker            = "x-oss-meta-easytv-upload"
	ossVideoAlgorithm       = "OSS4-HMAC-SHA256"
	ossVideoPayload         = "UNSIGNED-PAYLOAD"
)

var (
	ossEndpointPattern  = regexp.MustCompile(`^oss-([a-z0-9]+(?:-[a-z0-9]+)*)\.aliyuncs\.com$`)
	ossUploadIDPattern  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,512}$`)
	errMultipartOSS     = errors.New("分片存储操作失败，请重试")
	errMultipartMissing = errors.New("未找到分片上传任务")
	errMultipartSize    = errors.New("分片编号、大小或完整性不正确，请重新上传")
	errMultipartVideo   = errors.New("视频格式或文件内容无效，无法完成上传")
)

func videoPartCount(size int64) int { return int((size + videoPartSize - 1) / videoPartSize) }

func videoPartBytes(size int64, part int) int64 {
	if size <= 0 || size > videoMaxSize || part < 1 || part > videoPartCount(size) {
		return 0
	}
	return min(videoPartSize, size-int64(part-1)*videoPartSize)
}

type ossVideoV4 struct {
	region, stamp, scope, path string
}

// 地域由桶配置确定。服务端可以使用同地域内网地址，浏览器始终走公网域名。
func (s *OSSStorage) videoV4(key string, now time.Time) (ossVideoV4, error) {
	endpoint := ossEndpointPattern.FindStringSubmatch(s.Endpoint)
	if len(endpoint) != 2 || !isSafeKey(key) || s.Bucket == "" || s.KeyId == "" || s.KeySecret == "" {
		return ossVideoV4{}, errMultipartOSS
	}
	region := strings.TrimSuffix(endpoint[1], "-internal")
	stamp := now.UTC().Format("20060102T150405Z")
	scope := stamp[:8] + "/" + region + "/oss/aliyun_v4_request"
	escaped := strings.ReplaceAll(url.QueryEscape("/"+s.objectKey(key)), "+", "%20")
	return ossVideoV4{region, stamp, scope, strings.ReplaceAll(escaped, "%2F", "/")}, nil
}

func (s *OSSStorage) videoSignature(v ossVideoV4, method, query, headers, additional string) string {
	canonical := strings.Join([]string{method, "/" + s.Bucket + v.path, query, headers, additional, ossVideoPayload}, "\n")
	input := ossVideoAlgorithm + "\n" + v.stamp + "\n" + v.scope + "\n" + uploadDigest(canonical)
	key := []byte("aliyun_v4" + s.KeySecret)
	for _, field := range []string{v.stamp[:8], v.region, "oss", "aliyun_v4_request", input} {
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(field))
		key = mac.Sum(nil)
	}
	return hex.EncodeToString(key)
}

// OSS V4 URL 校验具体分片、请求域名和字节数。浏览器 PUT Blob，
// 由浏览器自动提供 Content-Length，不能由客户端扩大许可上传量。
func (s *OSSStorage) signVideoPart(u *model.AssetMultipartUpload, part int, now time.Time) (string, error) {
	length := videoPartBytes(u.Bytes, part)
	if length == 0 {
		return "", errMultipartSize
	}
	v, err := s.videoV4(u.StorageKey, now)
	if err != nil || !ossUploadIDPattern.MatchString(u.UploadId) {
		return "", errMultipartOSS
	}
	host := s.Bucket + "." + s.Endpoint
	const headers = "content-length;host"
	query := url.Values{
		"partNumber": {strconv.Itoa(part)}, "uploadId": {u.UploadId},
		"x-oss-additional-headers": {headers}, "x-oss-credential": {s.KeyId + "/" + v.scope},
		"x-oss-date": {v.stamp}, "x-oss-expires": {"600"}, "x-oss-signature-version": {ossVideoAlgorithm},
	}.Encode()
	block := fmt.Sprintf("content-length:%d\ncontent-type:application/octet-stream\nhost:%s\n", length, host)
	return "https://" + host + v.path + "?" + query + "&x-oss-signature=" + s.videoSignature(v, "PUT", query, block, headers), nil
}

func (s *OSSStorage) signVideoRequest(req *http.Request, headers map[string]string, key string) error {
	return s.signVideoRequestAt(req, headers, key, time.Now())
}

func (s *OSSStorage) signVideoRequestAt(req *http.Request, headers map[string]string, key string, now time.Time) error {
	v, err := s.videoV4(key, now)
	if err != nil {
		return err
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	req.Header.Set("Date", now.UTC().Format(http.TimeFormat))
	req.Header.Set("x-oss-date", v.stamp)
	req.Header.Set("x-oss-content-sha256", ossVideoPayload)
	// 按编码后的参数名排序。uploads、acl 等空值参数仅签参数名。
	params := strings.Split(strings.ReplaceAll(req.URL.RawQuery, "+", "%20"), "&")
	for i, p := range params {
		if name, value, _ := strings.Cut(p, "="); value == "" {
			params[i] = name
		}
	}
	sort.Slice(params, func(i, j int) bool {
		a, _, _ := strings.Cut(params[i], "=")
		b, _, _ := strings.Cut(params[j], "=")
		return a < b
	})
	var keys []string
	for name := range req.Header {
		name = strings.ToLower(name)
		if strings.HasPrefix(name, "x-oss-") || name == "content-type" || name == "content-md5" {
			keys = append(keys, name)
		}
	}
	sort.Strings(keys)
	var block strings.Builder
	for _, name := range keys {
		values := req.Header.Values(name)
		block.WriteString(name + ":")
		for i, value := range values {
			if i > 0 {
				block.WriteByte(',')
			}
			block.WriteString(strings.TrimSpace(value))
		}
		block.WriteByte('\n')
	}
	signature := s.videoSignature(v, req.Method, strings.Join(params, "&"), block.String(), "")
	req.Header.Set("Authorization", ossVideoAlgorithm+" Credential="+s.KeyId+"/"+v.scope+",Signature="+signature)
	return nil
}

type ossVideoPart struct {
	PartNumber int
	ETag       string
	Size       int64 `xml:",omitempty"`
}

// 后端 V4 签名覆盖 uploads、uploadId 或 acl 子资源。
// 不向客户端透传上游的错误正文、内部地址和签名。
func (s *OSSStorage) videoRequest(ctx context.Context, u *model.AssetMultipartUpload, method, query string, headers map[string]string, body []byte) (*http.Response, error) {
	if !isSafeKey(u.StorageKey) || (u.UploadId != "" && !ossUploadIDPattern.MatchString(u.UploadId)) {
		return nil, errMultipartOSS
	}
	req, err := http.NewRequestWithContext(ctx, method, s.objectURL(u.StorageKey)+query, bytes.NewReader(body))
	if err != nil {
		return nil, errMultipartOSS
	}
	if query == "?uploads" {
		req.Header.Set("Content-Type", u.Mime)
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/xml")
	}
	if err = s.signVideoRequest(req, headers, u.StorageKey); err != nil {
		return nil, err
	}
	client := *s.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := client.Do(req)
	if err != nil {
		return nil, errMultipartOSS
	}
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		return res, nil
	}
	res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return nil, errMultipartMissing
	}
	return nil, errMultipartOSS
}

func (s *OSSStorage) videoXML(ctx context.Context, u *model.AssetMultipartUpload, method, query string, headers map[string]string, body []byte, out any) error {
	res, err := s.videoRequest(ctx, u, method, query, headers, body)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if out != nil && xml.NewDecoder(io.LimitReader(res.Body, 512<<10)).Decode(out) != nil {
		return errMultipartOSS
	}
	return nil
}

func (s *OSSStorage) startVideo(ctx context.Context, u *model.AssetMultipartUpload) error {
	var result struct{ UploadId string }
	err := s.videoXML(ctx, u, "POST", "?uploads", map[string]string{uploadMarker: u.Id, "x-oss-object-acl": "private"}, nil, &result)
	if err != nil {
		return err
	}
	if !ossUploadIDPattern.MatchString(result.UploadId) {
		return errMultipartOSS
	}
	u.UploadId = result.UploadId
	return nil
}

func (s *OSSStorage) videoParts(ctx context.Context, u *model.AssetMultipartUpload) ([]ossVideoPart, error) {
	var result struct {
		XMLName     xml.Name `xml:"ListPartsResult"`
		IsTruncated bool
		Part        []ossVideoPart
	}
	// 最多 256 片，小于 ListParts 默认的 1000 片。
	err := s.videoXML(ctx, u, "GET", "?uploadId="+u.UploadId, nil, nil, &result)
	if err != nil {
		return nil, err
	}
	if result.IsTruncated {
		return nil, errMultipartSize
	}
	sort.Slice(result.Part, func(i, j int) bool { return result.Part[i].PartNumber < result.Part[j].PartNumber })
	last := 0
	for i, p := range result.Part {
		if p.PartNumber <= last || p.ETag == "" || p.Size <= 0 || p.Size != videoPartBytes(u.Bytes, p.PartNumber) {
			return nil, errMultipartSize
		}
		last = p.PartNumber
		result.Part[i].Size = 0
	}
	return result.Part, nil
}

func (s *OSSStorage) mergeVideo(ctx context.Context, u *model.AssetMultipartUpload) error {
	parts, err := s.videoParts(ctx, u)
	// 上一次请求可能已合并成功，随后断线。仍须严格校验对象标识、长度和实际内容。
	if errors.Is(err, errMultipartMissing) {
		return s.checkMergedVideo(ctx, u)
	}
	if err != nil {
		return err
	}
	if len(parts) != videoPartCount(u.Bytes) {
		return errMultipartSize
	}
	type CompleteMultipartUpload struct{ Part []ossVideoPart }
	body, err := xml.Marshal(CompleteMultipartUpload{parts})
	if err != nil {
		return errMultipartOSS
	}
	var result struct {
		XMLName xml.Name `xml:"CompleteMultipartUploadResult"`
	}
	return s.videoXML(ctx, u, "POST", "?uploadId="+u.UploadId, map[string]string{"x-oss-forbid-overwrite": "true", "x-oss-object-acl": "private"}, body, &result)
}

func matchesVideoObject(res *http.Response, u *model.AssetMultipartUpload) bool {
	return res.ContentLength == u.Bytes && res.Header.Get(uploadMarker) == u.Id
}

func (s *OSSStorage) checkMergedVideo(ctx context.Context, u *model.AssetMultipartUpload) error {
	res, err := s.videoRequest(ctx, u, "HEAD", "", nil, nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if !matchesVideoObject(res, u) {
		return errMultipartSize
	}
	return nil
}

func (s *OSSStorage) verifyVideo(ctx context.Context, u *model.AssetMultipartUpload, a *model.Asset) (string, error) {
	res, err := s.videoRequest(ctx, u, "GET", "", nil, nil)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if !matchesVideoObject(res, u) {
		return "", errMultipartSize
	}
	tmp, err := os.CreateTemp("", "easytv-verify-*")
	if err != nil {
		return "", errMultipartOSS
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, hash), io.LimitReader(res.Body, u.Bytes+1))
	if err != nil || n != u.Bytes {
		return "", errMultipartOSS
	}
	var header [12]byte
	if _, err = tmp.ReadAt(header[:], 0); err != nil || string(header[4:8]) != "ftyp" {
		return "", errMultipartVideo
	}
	if err = tmp.Close(); err != nil {
		return "", errMultipartOSS
	}
	probe, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	a.Duration, a.Width, a.Height, _ = ProbeMediaInfo(probe, tmp.Name())
	if a.Duration <= 0 || a.Width <= 0 || a.Height <= 0 {
		return "", errMultipartVideo
	}
	acl := "default"
	if s.PublicRead {
		acl = "public-read"
	}
	if err = s.videoXML(ctx, u, "PUT", "?acl", map[string]string{"x-oss-object-acl": acl}, nil, nil); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
