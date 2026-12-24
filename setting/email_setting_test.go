package setting

import (
	"testing"

	"easytv-api/common"
)

func TestEffectiveEmailConfig(t *testing.T) {
	base := common.EmailConfig{Enabled: true, From: "env@easytv.test", SMTPHost: "smtp.env", SMTPPort: 465, SMTPUser: "env", SMTPPass: "envpass"}
	db := map[string]string{
		EmailVerificationEnabled: "false",
		EmailProvider:            "Resend",
		SMTPFrom:                 " EasyTV <db@easytv.test> ",
		SMTPPort:                 "587",
		ResendApiKey:             "re_db",
		SMTPToken:                "",
	}
	cfg := EffectiveEmailConfig(base, func(k string) string { return db[k] })
	if cfg.Enabled || cfg.Provider != "resend" || cfg.From != "EasyTV <db@easytv.test>" || cfg.SMTPPort != 587 || cfg.ResendApiKey != "re_db" {
		t.Fatalf("db values should override: %+v", cfg)
	}
	if cfg.SMTPHost != "smtp.env" || cfg.SMTPPass != "envpass" {
		t.Fatalf("empty db values should fall back to env: %+v", cfg)
	}
	if got := EffectiveEmailConfig(common.EmailConfig{}, func(string) string { return "" }); got.Provider != "smtp" || got.Enabled {
		t.Fatalf("defaults: %+v", got)
	}
}

func TestEmailSecretsAreMasked(t *testing.T) {
	for _, key := range []string{SMTPToken, ResendApiKey, CloudflareEmailApiToken} {
		if !IsSecretSettingKey(key) {
			t.Errorf("%s should be treated as a secret", key)
		}
	}
	for _, key := range []string{SMTPServer, SMTPAccount, SMTPFrom, EmailProvider, CloudflareEmailAccountId, EmailVerificationEnabled} {
		if IsSecretSettingKey(key) {
			t.Errorf("%s should not be masked", key)
		}
	}
}
