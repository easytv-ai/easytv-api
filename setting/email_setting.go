package setting

import (
	"strconv"
	"strings"

	"easytv-api/common"
	"easytv-api/model"
)

// 邮件发信配置 key（DB setting 表，管理端可热更新；键名与网关站保持一致）。
// 生效方式同短信：env 为基线，DB 里填了的项覆盖基线，清空就回落到 env。
const (
	// EmailVerificationEnabled 发信开关。关闭时发验证码接口报「邮件服务未开通」
	EmailVerificationEnabled = "EmailVerificationEnabled"
	// EmailProvider 发信通道：smtp / resend / cloudflare
	EmailProvider = "EmailProvider"
	// SMTPFrom 发件人（三种通道共用），如 EasyTV <noreply@example.com>
	SMTPFrom = "SMTPFrom"

	SMTPServer  = "SMTPServer"
	SMTPPort    = "SMTPPort"
	SMTPAccount = "SMTPAccount"
	SMTPToken   = "SMTPToken"

	ResendApiKey = "ResendApiKey"

	CloudflareEmailAccountId = "CloudflareEmailAccountId"
	CloudflareEmailApiToken  = "CloudflareEmailApiToken"
)

// IsEmailSettingKey 是否邮件配置键。
func IsEmailSettingKey(key string) bool {
	switch key {
	case EmailVerificationEnabled, EmailProvider, SMTPFrom, SMTPServer, SMTPPort, SMTPAccount, SMTPToken,
		ResendApiKey, CloudflareEmailAccountId, CloudflareEmailApiToken:
		return true
	}
	return false
}

// LoadEmailConfigFromDB 以 env 为基线、叠加 DB setting 得到生效配置，整体替换 common 的当前配置。
// 在 model.InitSettingMap() 后（main.go）调用；每分钟 sync ticker 中也会调用。
func LoadEmailConfigFromDB() {
	cfg := EffectiveEmailConfig(common.EmailEnvConfig(), model.GetSetting)
	cfg.WebBase = strings.TrimRight(GetGrowthConfig().InviteBaseUrl, "/")
	common.SetEmailConfig(cfg)
}

// EffectiveEmailConfig 基线 + DB 覆盖（DB 值为空视为未设置）。get 注入便于测试。
func EffectiveEmailConfig(base common.EmailConfig, get func(string) string) common.EmailConfig {
	cfg := base
	text := func(key string, target *string) {
		if v := strings.TrimSpace(get(key)); v != "" {
			*target = v
		}
	}
	text(EmailProvider, &cfg.Provider)
	text(SMTPFrom, &cfg.From)
	text(SMTPServer, &cfg.SMTPHost)
	text(SMTPAccount, &cfg.SMTPUser)
	text(SMTPToken, &cfg.SMTPPass)
	text(ResendApiKey, &cfg.ResendApiKey)
	text(CloudflareEmailAccountId, &cfg.CloudflareAccountId)
	text(CloudflareEmailApiToken, &cfg.CloudflareApiToken)
	if port, err := strconv.Atoi(strings.TrimSpace(get(SMTPPort))); err == nil && port > 0 {
		cfg.SMTPPort = port
	}
	if v := strings.TrimSpace(get(EmailVerificationEnabled)); v != "" {
		cfg.Enabled = v == "true" || v == "1"
	}
	cfg.Provider = common.NormalizeEmailProvider(cfg.Provider)
	return cfg
}

// EmailSettingsForAdmin 管理端设置列表里的邮件项填成实际生效值（含 env 基线），密钥只标记是否已配置。
func EmailSettingsForAdmin(settings map[string]string) {
	cfg := common.CurrentEmailConfig()
	settings[EmailVerificationEnabled] = strconv.FormatBool(cfg.Enabled)
	settings[EmailProvider] = common.NormalizeEmailProvider(cfg.Provider)
	settings[SMTPFrom] = cfg.From
	settings[SMTPServer] = cfg.SMTPHost
	settings[SMTPPort] = strconv.Itoa(cfg.SMTPPort)
	settings[SMTPAccount] = cfg.SMTPUser
	settings[CloudflareEmailAccountId] = cfg.CloudflareAccountId
	for key, secret := range map[string]string{
		SMTPToken:               cfg.SMTPPass,
		ResendApiKey:            cfg.ResendApiKey,
		CloudflareEmailApiToken: cfg.CloudflareApiToken,
	} {
		settings[key] = ""
		if secret != "" {
			settings[key] = MaskedSecret
		}
	}
}
