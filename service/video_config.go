package service

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"errors"
	"strings"
	"sync"

	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/setting"
)

// 用一行保存开关、地域和成对凭据，避免只写入一半。Secret 后缀使通用配置列表也会脱敏。
const videoConfigPrefix = "VideoDeliverySecret"

func IsVideoConfigKey(key string) bool {
	return strings.HasPrefix(strings.ToLower(key), strings.ToLower(videoConfigPrefix))
}

func videoConfigKey() string {
	// 本地联调可与生产共用库，配置与转码队列使用相同的隔离范围。
	if tag := common.WorkerTag(); tag != "" {
		return videoConfigPrefix + "." + uploadDigest(tag)
	}
	return videoConfigPrefix
}

type videoConfig struct {
	Multipart *bool  `json:"multipart,omitempty"`
	IMS       *bool  `json:"ims,omitempty"`
	Region    string `json:"region,omitempty"`
	Keys      []byte `json:"keys,omitempty"`
}

func currentVideoConfig() videoConfig {
	var cfg videoConfig
	if raw, ok := model.CachedSetting(videoConfigKey()); ok && raw != "" {
		if err := common.UnmarshalJsonStr(raw, &cfg); err != nil {
			// 异常配置不自动启用计费服务。
			off := false
			return videoConfig{IMS: &off, Multipart: &off}
		}
	}
	return cfg
}

func (cfg videoConfig) multipartEnabled() bool {
	if cfg.Multipart != nil {
		return *cfg.Multipart
	}
	return common.GetEnvOrDefaultBool("OSS_MULTIPART_ENABLED", false)
}

func (cfg videoConfig) imsEnabled() bool {
	if cfg.IMS != nil {
		return *cfg.IMS
	}
	return common.GetEnvOrDefaultBool("COMMUNITY_IMS_ENABLED", false)
}

func (cfg videoConfig) workerEnabled() bool {
	return common.GetEnvOrDefaultBool("COMMUNITY_IMS_WORKER_ENABLED", cfg.imsEnabled())
}

func (cfg videoConfig) region() string {
	if cfg.Region != "" {
		return cfg.Region
	}
	return strings.TrimSpace(common.GetEnvOrDefaultString("IMS_REGION", "cn-hangzhou"))
}

func videoKeyCipher() (cipher.AEAD, error) {
	if !common.HasPrivateCryptoSecret() {
		return nil, errors.New("保存 IMS 凭据前，请先将 CRYPTO_SECRET 设置为独立的随机密钥")
	}
	key := sha256.Sum256([]byte("easytv/ims/v1\x00" + common.CryptoSecret))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (cfg videoConfig) imsClient() (*IMSClient, error) {
	var pair [2]string
	if len(cfg.Keys) != 0 {
		box, err := videoKeyCipher()
		if err != nil {
			return nil, err
		}
		raw, err := box.Open(nil, nil, cfg.Keys, []byte(videoConfigKey()))
		if err != nil || common.Unmarshal(raw, &pair) != nil {
			return nil, errors.New("IMS 凭据无法解密，请检查 CRYPTO_SECRET 或重新填写凭据")
		}
	}
	return newIMSClient(func(key, fallback string) string {
		if key == "IMS_REGION" {
			return cfg.region()
		}
		if len(cfg.Keys) != 0 {
			switch key {
			case "IMS_ACCESS_KEY_ID":
				return pair[0]
			case "IMS_ACCESS_KEY_SECRET":
				return pair[1]
			case "IMS_SECURITY_TOKEN":
				return "" // 不把环境中的临时令牌与后台的长期凭据混用
			}
		}
		return common.GetEnvOrDefaultString(key, fallback)
	})
}

type VideoConfigPatch struct {
	Multipart  *bool   `json:"multipart_enabled"`
	IMS        *bool   `json:"ims_enabled"`
	Region     *string `json:"ims_region"`
	KeyID      string  `json:"access_key_id"`
	Secret     string  `json:"access_key_secret"`
	UseEnvKeys bool    `json:"use_env_keys"`
}

type VideoConfigView struct {
	Multipart    bool   `json:"multipart_enabled"`
	IMS          bool   `json:"ims_enabled"`
	Region       string `json:"ims_region"`
	HasKeys      bool   `json:"has_keys"`
	StoredKeys   bool   `json:"stored_keys"`
	CanStoreKeys bool   `json:"can_store_keys"`
	OSS          bool   `json:"oss_ready"`
	FFmpeg       bool   `json:"ffmpeg"`
	FFprobe      bool   `json:"ffprobe"`
	Worker       bool   `json:"worker_enabled"`
	Isolated     bool   `json:"isolated"`
}

func AdminVideoConfig() VideoConfigView {
	cfg := currentVideoConfig()
	_, err := videoOSSStore()
	_, clientErr := cfg.imsClient()
	return VideoConfigView{
		Multipart: cfg.multipartEnabled(), IMS: cfg.imsEnabled(), Region: cfg.region(),
		HasKeys: clientErr == nil, StoredKeys: len(cfg.Keys) != 0, CanStoreKeys: common.HasPrivateCryptoSecret(),
		OSS: err == nil && model.StorageTrackingEnabled(model.DB), FFmpeg: FFmpegAvailable(), FFprobe: FFprobeAvailable(),
		Worker: cfg.workerEnabled(), Isolated: common.IsDevInstance(),
	}
}

func (cfg *videoConfig) apply(p VideoConfigPatch) error {
	id, secret := strings.TrimSpace(p.KeyID), strings.TrimSpace(p.Secret)
	if id != "" || secret != "" {
		if p.UseEnvKeys || id == "" || secret == "" || id == setting.MaskedSecret || secret == setting.MaskedSecret ||
			len(id) > 128 || len(secret) > 256 || strings.ContainsAny(id+secret, " \r\n\t\x00") {
			return errors.New("请同时填写有效的 IMS AccessKey ID 和 AccessKey Secret")
		}
		box, err := videoKeyCipher()
		if err != nil {
			return err
		}
		raw, err := common.Marshal([2]string{id, secret})
		if err != nil {
			return errPlaybackConfig
		}
		cfg.Keys = box.Seal(nil, nil, raw, []byte(videoConfigKey()))
	} else if p.UseEnvKeys {
		cfg.Keys = nil
	}
	if p.Region != nil {
		cfg.Region = strings.TrimSpace(*p.Region)
		if cfg.Region != "" && !imsDNSLabel.MatchString(cfg.Region) {
			return errors.New("IMS 地域格式无效")
		}
	}
	if p.Multipart != nil {
		if *p.Multipart {
			if _, err := videoOSSStore(); err != nil || !model.StorageTrackingEnabled(model.DB) {
				return errors.New("请检查 OSS 配置与存储追踪")
			}
		}
		cfg.Multipart = p.Multipart
	}
	if p.IMS != nil {
		cfg.IMS = p.IMS
	}
	if cfg.imsEnabled() && (p.IMS != nil || p.Region != nil || id != "" || p.UseEnvKeys) {
		if _, err := cfg.playbackStorage(); err != nil {
			return errors.New("请检查 OSS 配置，IMS 地域须与 OSS 一致")
		}
		if _, err := cfg.imsClient(); err != nil {
			return err
		}
	}
	return nil
}

var videoConfigMu sync.Mutex

func UpdateVideoConfig(p VideoConfigPatch) error {
	videoConfigMu.Lock()
	defer videoConfigMu.Unlock()
	cfg := currentVideoConfig()
	if err := cfg.apply(p); err != nil {
		return err
	}
	raw, err := common.Marshal(cfg)
	if err != nil || model.UpdateSetting(videoConfigKey(), string(raw)) != nil {
		return errors.New("视频配置保存失败")
	}
	return nil
}
