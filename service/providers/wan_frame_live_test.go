package providers

import (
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

// 工人实际用来判断互斥的函数，对着网关当前的万相参数表跑一遍。
func TestLiveWanFirstFrameExcludes(t *testing.T) {
	if os.Getenv("EASYTV_LIVE") != "1" {
		t.Skip("设置 EASYTV_LIVE=1 才请求网关模型详情")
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
	detail, err := FetchGatewayModelDetail("wan3.0-video", "")
	if err != nil || detail == nil {
		t.Fatalf("读不到万相详情：%v", err)
	}
	first, reference, known := InputRolesFromParams(detail.Params)
	if !known || !first || !reference {
		t.Fatalf("万相应同时声明首帧和参考视频：first=%v reference=%v known=%v", first, reference, known)
	}
	excludes, exKnown := FirstFrameExcludes(detail.Params)
	if !exKnown {
		t.Fatal("万相应写明首帧互斥")
	}
	joined := strings.Join(excludes, ",")
	for _, role := range []string{"reference_video", "reference_image"} {
		if !strings.Contains(joined, role) {
			t.Fatalf("首帧互斥缺少 %s：%s", role, joined)
		}
	}
}
