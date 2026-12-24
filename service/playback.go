package service

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"path"
	"strings"
	"time"

	"easytv-api/common"
	"easytv-api/model"
)

var (
	errPlaybackConfig     = errors.New("社区视频处理服务暂不可用，请联系管理员")
	errPlaybackSource     = errors.New("无法确认原视频的 OSS 存储位置，请重新上传成片")
	errPlaybackDimensions = errors.New("视频尺寸不适合在线转码，请检查分辨率")
	errPlaybackTransient  = errors.New("转码服务或存储暂时无法访问")
)

func PlaybackWorkerEnabled() bool {
	return common.GetEnvOrDefaultBool("COMMUNITY_IMS_WORKER_ENABLED", common.GetEnvOrDefaultBool("COMMUNITY_IMS_ENABLED", false))
}

func playbackStorage() (*OSSStorage, error) {
	s, err := videoOSSStore()
	if err != nil || s.Endpoint != "oss-"+strings.TrimSpace(common.GetEnvOrDefaultString("IMS_REGION", "cn-hangzhou"))+".aliyuncs.com" {
		return nil, errPlaybackConfig
	}
	return s, nil
}

func playbackSource(s *OSSStorage, a *model.Asset) (*model.PlaybackJob, error) {
	if a == nil || a.UserId <= 0 || a.Id <= 0 || a.Type != model.AssetTypeVideo ||
		!isSafeKey(a.StorageKey) || !videoPrefixPattern.MatchString(a.StorageKey) ||
		path.Clean(a.StorageKey) != a.StorageKey || strings.HasPrefix(a.StorageKey, "playback/") ||
		s.BaseUrl+"/"+s.objectKey(a.StorageKey) != a.Url {
		return nil, errPlaybackSource
	}
	target, err := storageTarget(s, a.StorageKey)
	if err != nil {
		return nil, errPlaybackSource
	}
	if a.FileId > 0 {
		var f model.StorageFile
		if err := model.DB.Where("id = ? AND state = ? AND object_identity = ?", a.FileId, model.FileReady, target.ObjectIdentity).First(&f).Error; err != nil ||
			len(f.Checksum) != 64 || (a.Size > 0 && f.Size != a.Size) {
			return nil, errPlaybackSource
		}
	}
	return model.NewPlaybackJob(a, target.ObjectIdentity), nil
}

func PreparePlayback(a *model.Asset) (*model.PlaybackJob, error) {
	if !common.GetEnvOrDefaultBool("COMMUNITY_IMS_ENABLED", false) {
		return nil, nil
	}
	s, err := playbackStorage()
	if err != nil {
		return nil, err
	}
	if _, err := NewIMSClient(); err != nil {
		return nil, errPlaybackConfig
	}
	if PlaybackWorkerEnabled() && (!FFmpegAvailable() || !FFprobeAvailable()) {
		return nil, errPlaybackConfig
	}
	return playbackSource(s, a)
}

// 预览保持独立的 MP4。HLS 以短边定档，长边受 IMS 的 4096px 上限约束。
// 码率只计视频，另有预览 64 Kbps、HLS 96 Kbps 的 AAC 音轨。
func playbackOutputs(j *model.PlaybackJob) ([]IMSOutput, error) {
	if j.Width < 128 || j.Height < 128 || j.Width > 65536 || j.Height > 65536 {
		return nil, errPlaybackDimensions
	}
	root := fmt.Sprintf("playback/v1/%s/%d/", j.PlaybackKey, j.Attempt)
	type profile struct {
		long, short, rate int
		name              string
	}
	preview := profile{640, 360, 436, "preview.mp4"}
	profiles := []profile{
		preview, {4096, 480, 904, ""}, {4096, 720, 2404, ""}, {4096, 1080, 4904, ""},
		{4096, 1440, 9904, ""}, {4096, 2160, 19904, ""},
	}
	legacy := j.Profile == model.PlaybackTwoTiersV1
	if legacy {
		// 旧任务已使用同一幂等令牌提交到云端。重试和轮询必须重建原有尺寸与路径。
		profiles = []profile{preview, {1280, 720, 2404, "720p/index.m3u8"}, {1920, 1080, 4904, "1080p/index.m3u8"}}
	}
	var out []IMSOutput
	for _, v := range profiles {
		x, y := v.long, v.short
		if j.Width < j.Height {
			x, y = y, x
		}
		scale := min(1.0, float64(x)/float64(j.Width), float64(y)/float64(j.Height))
		width, height := int(math.Round(float64(j.Width)*scale/2))*2, int(math.Round(float64(j.Height)*scale/2))*2
		width, height = min(width, j.Width&^1), min(height, j.Height&^1)
		if width < 128 || height < 128 {
			return nil, errPlaybackDimensions
		}
		if len(out) > 1 {
			last := out[len(out)-1]
			if min(width, height) == min(last.Width, last.Height) && (!legacy || last.Width == width && last.Height == height) {
				break
			}
		}
		if v.name == "" {
			v.name = fmt.Sprintf("%dp/index.m3u8", min(width, height))
		}
		out = append(out, IMSOutput{Key: root + v.name, Width: width, Height: height, Bitrate: v.rate})
	}
	// 缩放、去重后保留预览、前三档和实际最高档。1440p 源保留 1440p，4K 源跳过 1440p。
	const maxOutputs = 1 + 4
	if j.Profile == model.PlaybackFourTiers && len(out) > maxOutputs {
		out[maxOutputs-1] = out[len(out)-1]
		out = out[:maxOutputs]
	}
	return out, nil
}

// 旧上传入口有部分成片未记录尺寸。只探测已核对的本桶对象，禁用播放列表与本地文件协议。
func probePlayback(ctx context.Context, s *OSSStorage, j *model.PlaybackJob) error {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	data, err := exec.CommandContext(ctx, FFprobeBin(), "-v", "error", "-protocol_whitelist", "https,http,tcp,tls",
		"-format_whitelist", "mov,mp4,m4a,3gp,3g2,mj2,matroska,webm,avi,mpegts,flv", "-select_streams", "v:0",
		"-show_entries", "format=duration:stream=codec_type,width,height:stream_tags=rotate:stream_side_data=rotation",
		"-of", "json", s.objectURL(j.InputKey)).Output()
	if err != nil {
		return errPlaybackSource
	}
	d, width, height, _ := parseMediaInfo(data)
	if width <= 0 || height <= 0 {
		return errPlaybackSource
	}
	j.Width, j.Height = width, height
	if d > 0 && !math.IsInf(d, 0) {
		j.Duration = d
	}
	return nil
}

type playbackClient interface {
	Submit(context.Context, string, string, []IMSOutput) (string, error)
	Poll(context.Context, string, []IMSOutput) (bool, error)
}

// 同一尝试始终使用同一个幂等令牌，避免提交成功、落库前进程退出时重复收费。
func runPlaybackStep(ctx context.Context, client playbackClient, s *OSSStorage, j *model.PlaybackJob) error {
	if j.Width == 0 || j.Height == 0 {
		if err := probePlayback(ctx, s, j); err != nil {
			return err
		}
	}
	outputs, err := playbackOutputs(j)
	if err != nil {
		return err
	}
	if j.ParentJobId == "" {
		token := fmt.Sprintf("%.32s-%d", j.PlaybackKey, j.Attempt)
		id, err := client.Submit(ctx, j.InputKey, token, outputs)
		if IsIMSTerminal(err) {
			return err
		}
		if err != nil || id == "" {
			// 响应丢失时任务可能已经创建，手动重试也必须复用 ClientToken。
			return errPlaybackTransient
		}
		j.ParentJobId = id
		return nil
	}
	done, err := client.Poll(ctx, j.ParentJobId, outputs)
	if err != nil && !IsIMSTerminal(err) {
		return errPlaybackTransient
	}
	if err != nil || !done {
		return err
	}
	if err := verifyPlayback(ctx, s, j, outputs); err != nil {
		return err
	}
	j.Status = model.PlaybackReady
	return nil
}

func advancePlayback(ctx context.Context, client playbackClient, s *OSSStorage, j *model.PlaybackJob) {
	now := common.GetTimestamp()
	if now-j.StartedAt > 24*3600 {
		j.Status, j.LastError = model.PlaybackFailed, "timeout"
		return
	}
	// 在提交计费请求和公开之前都检查发布意图。配置切桶时不得用旧任务读写新桶。
	requested, err := model.PlaybackRequested(j)
	if err == nil && !requested {
		j.Status, j.LastError = model.PlaybackFailed, "withdrawn"
		return
	}
	if err == nil {
		a := &model.Asset{Id: j.AssetId, UserId: j.UserId, TeamId: j.TeamId, FileId: j.FileId, StorageKey: j.InputKey, Url: j.SourceUrl, Type: model.AssetTypeVideo}
		var current *model.PlaybackJob
		current, err = playbackSource(s, a)
		if err == nil {
			var ok bool
			j.Profile, ok = current.ProfileForKey(j.PlaybackKey)
			if !ok {
				err = errPlaybackSource
			}
		}
	}
	if err == nil {
		err = runPlaybackStep(ctx, client, s, j)
	}
	j.NextAt = common.GetTimestamp() + 10
	if err == nil {
		j.Failures, j.LastError = 0, ""
		return
	}
	j.Failures++
	j.LastError = playbackFailure(err)
	if IsIMSTerminal(err) || errors.Is(err, errPlaybackDimensions) || j.Failures >= 6 {
		j.Status = model.PlaybackFailed
	} else {
		j.NextAt = common.GetTimestamp() + int64(5<<j.Failures)
	}
	common.SysError(fmt.Sprintf("社区视频处理异常 asset=%d attempt=%d reason=%s failures=%d", j.AssetId, j.Attempt, j.LastError, j.Failures))
}

func playbackFailure(err error) string {
	switch {
	case errors.Is(err, errPlaybackTransient), errors.Is(err, context.DeadlineExceeded):
		return "transient"
	case errors.Is(err, errPlaybackSource):
		return "source"
	case errors.Is(err, errPlaybackDimensions):
		return "dimensions"
	case errors.Is(err, errPlaybackOutput):
		return "output"
	default:
		return "ims"
	}
}

// 每个 API 进程串行调度，轮询期间不占用剪辑与合成的 FFmpeg 槽位。
func ServePlaybackQueue(ctx context.Context, onPublish func(*model.Work)) {
	if !FFmpegAvailable() || !FFprobeAvailable() {
		common.SysError("社区视频处理未启动，缺少 FFmpeg 或 ffprobe")
		return
	}
	client, err := NewIMSClient()
	if err != nil {
		common.SysError(errPlaybackConfig.Error())
		return
	}
	var delay time.Duration
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = 3 * time.Second
		s, err := playbackStorage()
		if err != nil {
			common.SysError(errPlaybackConfig.Error())
			delay = time.Minute
			continue
		}
		job, err := model.ClaimPlayback()
		if err != nil {
			common.SysError("社区视频任务领取失败")
			continue
		}
		if job == nil {
			continue
		}
		step, cancel := context.WithTimeout(ctx, (model.PlaybackLeaseSeconds-30)*time.Second)
		advancePlayback(step, client, s, job)
		cancel()
		if ctx.Err() != nil {
			return
		}
		works, err := model.SavePlayback(job)
		if err != nil {
			common.SysError("社区视频任务状态保存失败")
			continue
		}
		for _, w := range works {
			onPublish(w)
		}
		delay = 300 * time.Millisecond
	}
}
