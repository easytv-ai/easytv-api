package service

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"easytv-api/model"
)

// IMSOutput 与 OSSStorage 使用相同的相对 key。Bitrate 只计视频，单位 Kbps。
type IMSOutput struct {
	Key                    string
	Width, Height, Bitrate int
}

type IMSClient struct {
	host, root, ossHost  string
	keyID, secret, token string
	http                 *http.Client
}

type imsTerminalError struct{ error }

// IsIMSTerminal 标识重试相同请求无法恢复的错误。传输失败时应复用原 ClientToken。
func IsIMSTerminal(err error) bool {
	var e imsTerminalError
	return errors.As(err, &e)
}

var (
	imsDNSLabel   = regexp.MustCompile("^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$")
	imsIdentifier = regexp.MustCompile("^[a-zA-Z0-9_.-]{1,128}$")
)

func NewIMSClient() (*IMSClient, error) {
	return currentVideoConfig().imsClient()
}

func newIMSClient(getenv func(string, string) string) (*IMSClient, error) {
	region := strings.TrimSpace(getenv("IMS_REGION", "cn-hangzhou"))
	bucket := strings.TrimSpace(getenv("OSS_BUCKET", ""))
	prefix := strings.Trim(strings.TrimSpace(getenv("OSS_PREFIX", "easytv")), "/")
	if !imsDNSLabel.MatchString(region) || !imsDNSLabel.MatchString(bucket) || (prefix != "" && !imsSafeKey(prefix)) {
		return nil, errors.New("IMS_REGION、OSS_BUCKET 或 OSS_PREFIX 配置无效")
	}
	c := &IMSClient{
		host:    "ice." + region + ".aliyuncs.com",
		root:    "oss://" + bucket + "/",
		ossHost: bucket + ".oss-" + region + ".aliyuncs.com",
		keyID:   strings.TrimSpace(getenv("IMS_ACCESS_KEY_ID", "")),
		secret:  strings.TrimSpace(getenv("IMS_ACCESS_KEY_SECRET", "")),
		token:   strings.TrimSpace(getenv("IMS_SECURITY_TOKEN", "")),
		http: &http.Client{
			Timeout:       20 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	if c.keyID == "" || c.secret == "" {
		return nil, errors.New("未配置 IMS_ACCESS_KEY_ID 或 IMS_ACCESS_KEY_SECRET")
	}
	if prefix != "" {
		c.root += prefix + "/"
	}
	return c, nil
}

func imsSafeKey(key string) bool {
	// IMS 识别路径占位符。禁止模板、签名参数或二次编码改变写入目标。
	return isSafeKey(key) && key != "." && path.Clean(key) == key &&
		!strings.ContainsAny(key, "%{}?#\r\n\x00")
}

// Submit 一次提交所有档位。ICE 2020-11-09 的 InputGroup 和 OutputGroup
// 按 JSON 字符串放入 RPC 查询参数，OverwriteParams 中的数值和开关均为字符串。
func (c *IMSClient) Submit(ctx context.Context, sourceKey, clientToken string, outputs []IMSOutput) (string, error) {
	if !imsSafeKey(sourceKey) || strings.TrimSpace(clientToken) == "" || len(outputs) == 0 {
		return "", imsTerminalError{errors.New("IMS 转码输入或幂等标识无效")}
	}
	input, err := json.Marshal([]map[string]string{{"Type": "OSS", "Media": c.root + sourceKey}})
	if err != nil {
		return "", imsTerminalError{err}
	}
	group := make([]map[string]any, 0, len(outputs))
	seen := map[string]bool{sourceKey: true}
	for _, out := range outputs {
		if !imsSafeKey(out.Key) || seen[out.Key] {
			return "", imsTerminalError{errors.New("IMS 转码目标路径无效或重复")}
		}
		seen[out.Key] = true
		config, err := out.transcodeConfig()
		if err != nil {
			return "", err
		}
		group = append(group, map[string]any{
			"Output":        map[string]string{"Type": "OSS", "Media": c.root + out.Key},
			"ProcessConfig": map[string]any{"Transcode": config},
		})
	}
	output, err := json.Marshal(group)
	if err != nil {
		return "", imsTerminalError{err}
	}
	job, err := c.call(ctx, "SubmitTranscodeJob", url.Values{
		"InputGroup": {string(input)}, "OutputGroup": {string(output)}, "ClientToken": {clientToken},
	})
	if err != nil {
		return "", err
	}
	return job.ParentJobId, nil
}

func (out IMSOutput) transcodeConfig() (map[string]any, error) {
	if min(out.Width, out.Height) < 128 || max(out.Width, out.Height) > 4096 || out.Width%2 != 0 || out.Height%2 != 0 ||
		out.Bitrate < 10 || out.Bitrate > 50000 {
		return nil, imsTerminalError{errors.New("IMS 转码分辨率或码率无效")}
	}
	// 预置普通转码模板，按原片方向和比例覆盖宽、高，不使用收费更高的窄带高清模板。
	format := strings.TrimPrefix(path.Ext(out.Key), ".")
	template, audio := "S00000001-100021", "64"
	params := map[string]any{
		"Container": map[string]string{"Format": format},
		"Video": map[string]string{
			// IMS 长短边模式按输入方向还原宽高，避免竖屏被压成横向编码再靠像素比例拉伸。
			"Codec": "H.264", "PixFmt": "yuv420p", "LongShortMode": "true",
			"Width": strconv.Itoa(max(out.Width, out.Height)), "Height": strconv.Itoa(min(out.Width, out.Height)), "Bitrate": strconv.Itoa(out.Bitrate),
		},
		// 输入分辨率或码率较低则沿用输入值。不要开启会导致任务失败的 *Fail 开关。
		"TransConfig": map[string]string{"IsCheckReso": "true", "IsCheckVideoBitrate": "true", "AdjDarMethod": "rescale"},
	}
	switch format {
	case "mp4":
	case "m3u8":
		template, audio = "S00000001-200031", "96"
		// 旧版小尺寸任务也在 720p 或 1080p 目录里，以相同 ClientToken 重提时保留原模板。
		// 1440p、2160p 使用普通转码模板，实际尺寸与码率均由 OverwriteParams 指定。
		switch {
		case path.Base(path.Dir(out.Key)) == "480p":
			template = "S00000001-200021"
		case min(out.Width, out.Height) > 720:
			template = "S00000001-200041"
		}
		params["MuxConfig"] = map[string]any{"Segment": map[string]string{"Duration": "6"}}
	default:
		return nil, imsTerminalError{errors.New("IMS 转码输出仅支持 mp4 或 m3u8")}
	}
	params["Audio"] = map[string]string{"Codec": "AAC", "Bitrate": audio}
	return map[string]any{"TemplateId": template, "OverwriteParams": params}, nil
}

type imsParentJob struct {
	ParentJobId, Status string
	TranscodeJobList    []struct {
		Status string
		Output struct{ Media string }
	}
}

// Poll 的主任务 Success 只表示至少一个子任务成功，不能据此直接发布。
func (c *IMSClient) Poll(ctx context.Context, parentJobID string, outputs []IMSOutput) (bool, error) {
	if !imsIdentifier.MatchString(parentJobID) || len(outputs) == 0 {
		return false, imsTerminalError{errors.New("IMS 转码任务参数无效")}
	}
	job, err := c.call(ctx, "GetTranscodeJob", url.Values{"ParentJobId": {parentJobID}})
	if err != nil {
		return false, err
	}
	if job.ParentJobId != parentJobID {
		return false, imsTerminalError{errors.New("IMS 转码任务 ID 不匹配")}
	}
	switch job.Status {
	case "Fail", "Deleted":
		return false, imsTerminalError{errors.New("IMS 转码任务失败或已删除")}
	case "Success":
	default:
		return false, nil
	}
	if len(job.TranscodeJobList) != len(outputs) {
		return false, imsTerminalError{errors.New("IMS 转码结果数量不匹配")}
	}
	remaining := make(map[string]bool, len(outputs))
	for _, output := range outputs {
		remaining[c.root+output.Key] = true
	}
	for _, sub := range job.TranscodeJobList {
		if sub.Status != "Success" {
			return false, imsTerminalError{errors.New("IMS 存在未成功的转码子任务")}
		}
		// Output.Media 可返回 OSS URI 或同一桶的 HTTP 地址。只比对路径，不访问返回的 URL。
		media := sub.Output.Media
		if u, err := url.Parse(media); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host == c.ossHost {
			bucket, _, _ := strings.Cut(c.ossHost, ".")
			media = "oss://" + bucket + u.Path
		}
		if !remaining[media] {
			return false, imsTerminalError{errors.New("IMS 转码子任务输出路径不匹配")}
		}
		delete(remaining, media)
	}
	return true, nil
}

func (c *IMSClient) call(ctx context.Context, action string, query url.Values) (*imsParentJob, error) {
	result, err := c.request(ctx, action, query)
	if err != nil {
		return nil, err
	}
	if !imsIdentifier.MatchString(result.TranscodeParentJob.ParentJobId) {
		return nil, fmt.Errorf("IMS %s 返回异常", action)
	}
	return &result.TranscodeParentJob, nil
}

type imsResponse struct {
	Code, RequestId    string
	TranscodeParentJob imsParentJob
	MediaInfoJob       struct {
		Status            string
		MediaInfoProperty struct {
			FileBasicInfo       struct{ Duration string }
			VideoStreamInfoList []struct{ Width, Height, Rotate, Duration string }
		}
	}
}

// 旧资产或非 MP4 上传可能缺尺寸，只在后台读取已核对的本桶源文件信息。
func (c *IMSClient) probePlayback(ctx context.Context, j *model.PlaybackJob) error {
	if !imsSafeKey(j.InputKey) {
		return errPlaybackSource
	}
	input, _ := json.Marshal(map[string]string{"Type": "OSS", "Media": c.root + j.InputKey})
	res, err := c.request(ctx, "SubmitSyncMediaInfoJob", url.Values{"Input": {string(input)}})
	if err != nil {
		if IsIMSTerminal(err) {
			return err
		}
		return errPlaybackTransient
	}
	info := res.MediaInfoJob.MediaInfoProperty
	if strings.HasPrefix(strings.ToLower(res.MediaInfoJob.Status), "fail") || len(info.VideoStreamInfoList) == 0 {
		return errPlaybackSource
	}
	stream := info.VideoStreamInfoList[0]
	w, _ := strconv.Atoi(stream.Width)
	h, _ := strconv.Atoi(stream.Height)
	if w <= 0 || h <= 0 {
		return errPlaybackSource
	}
	if rot, _ := strconv.Atoi(stream.Rotate); rot%180 == 90 || rot%180 == -90 {
		w, h = h, w
	}
	j.Width, j.Height = w, h
	duration, err := strconv.ParseFloat(info.FileBasicInfo.Duration, 64)
	if err != nil || duration <= 0 {
		duration, _ = strconv.ParseFloat(stream.Duration, 64)
	}
	if duration > 0 && !math.IsInf(duration, 0) {
		j.Duration = duration
	}
	return nil
}

func (c *IMSClient) request(ctx context.Context, action string, query url.Values) (*imsResponse, error) {
	u := url.URL{Scheme: "https", Host: c.host, Path: "/", RawQuery: strings.ReplaceAll(query.Encode(), "+", "%20")}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), nil)
	if err != nil {
		return nil, imsTerminalError{errors.New("IMS 接口地址无效")}
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	req.Header.Set("x-acs-action", action)
	req.Header.Set("x-acs-version", "2020-11-09")
	req.Header.Set("x-acs-date", time.Now().UTC().Format(time.RFC3339))
	req.Header.Set("x-acs-signature-nonce", hex.EncodeToString(nonce[:]))
	c.sign(req)
	resp, err := c.http.Do(req)
	if err != nil {
		// url.Error 包含请求中的原片路径和 ClientToken，不写入任务记录。
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("IMS %s 请求失败", action)
	}
	defer resp.Body.Close()
	var result imsResponse
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result)
	code := resp.StatusCode
	if code != http.StatusOK || result.Code != "" && result.Code != "Success" {
		if !imsIdentifier.MatchString(result.Code) {
			result.Code = "Unknown"
		}
		if !imsIdentifier.MatchString(result.RequestId) {
			result.RequestId = "-"
		}
		failure := fmt.Errorf("IMS %s HTTP %d %s (RequestId %s)", action, code, result.Code, result.RequestId)
		if code >= 500 || code == http.StatusRequestTimeout || code == http.StatusTooManyRequests ||
			strings.HasPrefix(result.Code, "Throttling") || strings.HasPrefix(result.Code, "InternalError") {
			return nil, failure
		}
		return nil, imsTerminalError{failure}
	}
	if err != nil {
		return nil, fmt.Errorf("IMS %s 返回异常", action)
	}
	return &result, nil
}

// 阿里云 OpenAPI ACS3 签名。各接口都是 POST /，空请求体，参数按 RFC3986 编码。
// https://help.aliyun.com/zh/sdk/product-overview/v3-request-structure-and-signature
func (c *IMSClient) sign(req *http.Request) {
	const algorithm = "ACS3-HMAC-SHA256"
	digest := fmt.Sprintf("%x", sha256.Sum256(nil))
	req.Header.Set("x-acs-content-sha256", digest)
	names := []string{"host", "x-acs-action", "x-acs-content-sha256", "x-acs-date"}
	if c.token != "" {
		req.Header.Set("x-acs-security-token", c.token)
		names = append(names, "x-acs-security-token")
	}
	names = append(names, "x-acs-signature-nonce", "x-acs-version")
	signed := strings.Join(names, ";")
	var headers strings.Builder
	fmt.Fprintf(&headers, "host:%s\n", req.Host)
	for _, k := range names[1:] {
		fmt.Fprintf(&headers, "%s:%s\n", k, req.Header.Get(k))
	}
	canonical := strings.Join([]string{req.Method, "/", req.URL.RawQuery, headers.String(), signed, digest}, "\n")
	mac := hmac.New(sha256.New, []byte(c.secret))
	fmt.Fprintf(mac, "%s\n%x", algorithm, sha256.Sum256([]byte(canonical)))
	req.Header.Set("Authorization", fmt.Sprintf("%s Credential=%s,SignedHeaders=%s,Signature=%x", algorithm, c.keyID, signed, mac.Sum(nil)))
}
