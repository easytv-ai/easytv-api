package service

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"easytv-api/common"
	"easytv-api/model"
)

func useModuleRoot(t *testing.T) {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			if err := os.Chdir(dir); err != nil {
				t.Fatal(err)
			}
			return
		}
		dir = filepath.Dir(dir)
	}
	t.Fatal("找不到模块根目录")
}

// 对着真实的上一镜成片和当前万相参数表走一遍第二镜衔接。
// 不提交视频任务，不扣积分。默认跳过，避免普通 go test 去打数据库和对象存储。
func TestLiveViralSecondShotUsesImageFirstFrame(t *testing.T) {
	if os.Getenv("EASYTV_LIVE") != "1" {
		t.Skip("设置 EASYTV_LIVE=1 才打真实素材和对象存储")
	}
	useModuleRoot(t)
	if err := common.LoadEnvFile(); err != nil {
		t.Fatal(err)
	}
	common.InitEnv()
	if err := model.InitDB(); err != nil {
		t.Fatal(err)
	}
	if err := model.InitSettingMap(); err != nil {
		t.Fatal(err)
	}
	if err := InitStorage(); err != nil {
		t.Fatal(err)
	}

	video, err := model.GetAssetByIdUnscoped(679)
	if err != nil {
		t.Fatal(err)
	}
	if video.Type != model.AssetTypeVideo || !strings.HasPrefix(video.Url, "http") {
		t.Fatalf("素材 679 应是可截帧的视频，type=%s http=%v", video.Type, strings.HasPrefix(video.Url, "http"))
	}

	excludes := liveFirstFrameExcludes(t)
	for _, role := range []string{"reference_video", "reference_image"} {
		if !liveContains(excludes, role) {
			t.Fatalf("万相首帧应排除 %s，实际 %v", role, excludes)
		}
	}
	oldRoles, oldExcludes := videoRoleReader, firstFrameExcludesReader
	videoRoleReader = func(string) (bool, bool, bool) { return true, true, true }
	firstFrameExcludesReader = func(string) ([]string, bool) { return excludes, true }
	t.Cleanup(func() {
		videoRoleReader, firstFrameExcludesReader = oldRoles, oldExcludes
	})

	it := &model.GenerationBatchItem{
		Model:   "wan3.0-video",
		Params:  `{"mode":"reference","duration":3,"resolution":"480P"}`,
		Inputs:  `[{"asset_id":661,"role":"reference_video"},{"asset_id":8,"role":"reference"}]`,
		Depends: `[{"node_id":"video-5","role":"first_frame","from":"last_frame"}]`,
	}
	fail, changed := settleLastFrameItem(video.UserId, it, func(string) (*model.Asset, bool) {
		return video, true
	})
	if fail != "" || !changed {
		t.Fatalf("衔接失败 fail=%q changed=%v", fail, changed)
	}
	if strings.Contains(it.Inputs, "reference_video") || strings.Contains(it.Inputs, `"role":"reference"`) {
		t.Fatalf("第二镜仍带着和首帧互斥的素材：%s", it.Inputs)
	}
	if !strings.Contains(it.Params, `"fl2v"`) {
		t.Fatalf("参考视频拿掉后应改成首帧驱动：%s", it.Params)
	}
	frameId := 0
	for _, dep := range it.ParseDepends() {
		if dep.From == model.BatchDependFromLastFrame {
			frameId = dep.AssetId
		}
	}
	if frameId <= 0 {
		t.Fatalf("没有记下末帧图片：%s", it.Depends)
	}
	frame, err := model.GetAssetByIdUnscoped(frameId)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if frame.StorageKey != "" && DefaultStorage != nil {
			_ = DefaultStorage.Remove(frame.StorageKey)
		}
		model.DB.Delete(&model.Asset{}, frame.Id)
	})
	if frame.Type != model.AssetTypeImage || frame.Mime != "image/jpeg" || frame.Size < 100 {
		t.Fatalf("末帧不是可用图片 id=%d type=%s mime=%s size=%d", frame.Id, frame.Type, frame.Mime, frame.Size)
	}
	if !jpegURL(t, frame.Url) {
		t.Fatalf("末帧地址返回的不是 JPEG id=%d", frame.Id)
	}

	var graph map[string]composeGraphNode
	inputs, ready, err := batchInputs(&model.GenerationBatch{UserId: video.UserId}, it, map[string]*model.GenerationBatchItem{}, &graph)
	if !ready || err != nil {
		t.Fatal("末帧已经抽好，第二镜应该可以提交")
	}
	gotFrame := false
	for _, in := range inputs {
		if in.AssetId == video.Id {
			t.Fatalf("提交里仍有上一段视频 %d role=%s", in.AssetId, in.Role)
		}
		if in.Role == "reference_video" || in.Role == "reference" || in.Role == "reference_image" {
			t.Fatalf("提交里仍有互斥素材 %+v", in)
		}
		if in.Role == "first_frame" {
			gotFrame = true
			if in.AssetId != frame.Id {
				t.Fatalf("首帧应是末帧图 %d，实际 %d", frame.Id, in.AssetId)
			}
		}
	}
	if !gotFrame {
		t.Fatalf("提交里没有首帧：%+v", inputs)
	}
	checked, err := imageRolesUseFrames(video.UserId, video.TeamId, inputs)
	if err != nil {
		t.Fatal(err)
	}
	if len(checked) != 1 || checked[0].AssetId != frame.Id || checked[0].Role != "first_frame" {
		t.Fatalf("提交前复核应只剩末帧图：%+v", checked)
	}
	t.Logf("第二镜将提交 image %d（%d 字节）作为 first_frame，不含参考视频", frame.Id, frame.Size)
}

func liveFirstFrameExcludes(t *testing.T) []string {
	t.Helper()
	res, err := http.Get("http://127.0.0.1:8383/generation/models/detail?model=wan3.0-video")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Data struct {
			Params json.RawMessage `json:"params"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatal(err)
	}
	var cats map[string]struct {
		Properties map[string]struct {
			MediaConstraints map[string]struct {
				Excludes []string `json:"excludes"`
			} `json:"media_constraints"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(payload.Data.Params, &cats); err != nil {
		t.Fatal(err)
	}
	rule, ok := cats["video"].Properties["input_references"].MediaConstraints["first_frame"]
	if !ok {
		t.Fatal("运行中的接口没有返回万相首帧互斥规则")
	}
	return rule.Excludes
}

func liveContains(list []string, want string) bool {
	for _, item := range list {
		if strings.EqualFold(item, want) {
			return true
		}
	}
	return false
}

func jpegURL(t *testing.T, raw string) bool {
	t.Helper()
	res, err := http.Get(raw)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	buf := make([]byte, 3)
	n, _ := io.ReadFull(res.Body, buf)
	return res.StatusCode == http.StatusOK && n == 3 && buf[0] == 0xff && buf[1] == 0xd8 && buf[2] == 0xff
}
