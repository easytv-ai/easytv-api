package service

import (
	"errors"
	"strings"
	"testing"

	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/setting"
	"github.com/DATA-DOG/go-sqlmock"
)

func TestVideoConfigHotUpdate(t *testing.T) {
	mock, _ := setupMultipartSession(t)
	t.Setenv("WORKER_TAG", "video-config-test")
	t.Setenv("OSS_MULTIPART_ENABLED", "false")
	t.Setenv("COMMUNITY_IMS_ENABLED", "false")
	t.Setenv("COMMUNITY_IMS_WORKER_ENABLED", "")
	t.Setenv("OSS_BUCKET", "examplebucket")
	t.Setenv("OSS_PREFIX", "demo")
	t.Setenv("IMS_REGION", "cn-hangzhou")
	t.Setenv("IMS_ACCESS_KEY_ID", "environment-id")
	t.Setenv("IMS_ACCESS_KEY_SECRET", "environment-secret")
	t.Setenv("IMS_SECURITY_TOKEN", "temporary")
	key := videoConfigKey()
	t.Cleanup(func() { model.SetSettingCache(key, "") })
	oldSecret := common.CryptoSecret
	common.CryptoSecret = "test-only-random-configuration-secret"
	t.Cleanup(func() { common.CryptoSecret = oldSecret })
	mediaBinsMu.Lock()
	old, probe := ffmpegBin, ffprobeBin
	ffmpegBin, ffprobeBin = "missing-ffmpeg", "missing-ffprobe"
	mediaBinsMu.Unlock()
	t.Cleanup(func() {
		mediaBinsMu.Lock()
		ffmpegBin, ffprobeBin = old, probe
		mediaBinsMu.Unlock()
	})
	save := func(p VideoConfigPatch) {
		t.Helper()
		mock.ExpectBegin()
		mock.ExpectExec("UPDATE .*setting").WithArgs(sqlmock.AnyArg(), key).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()
		if err := UpdateVideoConfig(p); err != nil {
			t.Fatal(err)
		}
	}
	if view := AdminVideoConfig(); view.IMS || view.Multipart || !view.HasKeys || view.StoredKeys {
		t.Fatal("missing environment fallback")
	}
	on, off := true, false
	save(VideoConfigPatch{Multipart: &on, IMS: &on, KeyID: "configured-id", Secret: "configured-secret"})
	if _, err := videoStore(); err != nil || !PlaybackWorkerEnabled() {
		t.Fatal("switches not live", err)
	}
	raw, _ := model.CachedSetting(key)
	view, _ := common.Marshal(AdminVideoConfig())
	if strings.Contains(raw, "configured-") || strings.Contains(string(view), "configured-") || !setting.IsSecretSettingKey(key) {
		t.Fatal("raw credentials exposed")
	}
	wrongRegion := "cn-shanghai"
	for _, p := range []VideoConfigPatch{{KeyID: "partial"}, {Region: &wrongRegion}, {KeyID: setting.MaskedSecret, Secret: "value"}} {
		if UpdateVideoConfig(p) == nil {
			t.Fatal("accepted invalid patch")
		}
	}
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE .*setting").WillReturnError(errors.New("unavailable"))
	mock.ExpectRollback()
	if UpdateVideoConfig(VideoConfigPatch{IMS: &off}) == nil || !PlaybackWorkerEnabled() {
		t.Fatal("failed save changed live configuration")
	}
	save(VideoConfigPatch{Multipart: &off})
	client, err := NewIMSClient()
	if err != nil || client.keyID != "configured-id" || client.secret != "configured-secret" || client.token != "" {
		t.Fatal("blank patch lost credentials or reused STS token", err)
	}
	if _, err := videoStore(); !errors.Is(err, errMultipartDisabled) {
		t.Fatal("multipart override did not disable")
	}
	t.Setenv("WORKER_TAG", "other-instance")
	if AdminVideoConfig().StoredKeys || PlaybackWorkerEnabled() {
		t.Fatal("test configuration leaked to another tag")
	}
	t.Setenv("WORKER_TAG", "video-config-test")
	t.Setenv("COMMUNITY_IMS_WORKER_ENABLED", "false")
	if PlaybackWorkerEnabled() || !AdminVideoConfig().IMS {
		t.Fatal("worker override lost")
	}
	save(VideoConfigPatch{IMS: &off, UseEnvKeys: true})
	client, err = NewIMSClient()
	if err != nil || client.keyID != "environment-id" || client.token != "temporary" {
		t.Fatal("environment credentials not restored", err)
	}
	if job, err := PreparePlayback(nil); err != nil || job != nil {
		t.Fatal("disabled playback must not enqueue")
	}
}

func TestVideoConfigKeyProtection(t *testing.T) {
	old := common.CryptoSecret
	t.Cleanup(func() { common.CryptoSecret = old })
	common.CryptoSecret = ""
	var cfg videoConfig
	if cfg.apply(VideoConfigPatch{KeyID: "example", Secret: "example"}) == nil {
		t.Fatal("saved keys without private encryption secret")
	}
	if !IsVideoConfigKey(strings.ToLower(videoConfigKey())) || IsVideoConfigKey("FFprobePath") {
		t.Fatal("unexpected generic setting guard")
	}
}
