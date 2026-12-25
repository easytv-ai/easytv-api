package setting

import (
	"easytv-api/model"
	"strings"
)

// 老站点未设置开关时，保留原有登录、注册能力。
func LoginSwitch(key string) bool {
	value, _ := model.CachedSetting(key)
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "0", "false", "off":
		return false
	default:
		return true
	}
}

func RegistrationEnabled() bool { return LoginSwitch("RegisterEnabled") }
func PasswordRegistrationEnabled() bool {
	return RegistrationEnabled() && LoginSwitch("PasswordRegisterEnabled")
}
func PasswordLoginEnabled() bool { return LoginSwitch("PasswordLoginEnabled") }
