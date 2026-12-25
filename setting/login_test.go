package setting

import (
	"easytv-api/model"
	"testing"
)

func TestRegistrationSwitches(t *testing.T) {
	for _, key := range []string{"PasswordLoginEnabled", "PasswordRegisterEnabled", "RegisterEnabled"} {
		old, _ := model.CachedSetting(key)
		t.Cleanup(func() { model.SetSettingCache(key, old) })
		model.SetSettingCache(key, "")
	}
	if !PasswordLoginEnabled() || !PasswordRegistrationEnabled() {
		t.Fatal("default")
	}
	model.SetSettingCache("PasswordLoginEnabled", "false")
	if PasswordLoginEnabled() || !PasswordRegistrationEnabled() {
		t.Fatal("login independent")
	}
	model.SetSettingCache("PasswordRegisterEnabled", "0")
	if PasswordRegistrationEnabled() || !RegistrationEnabled() {
		t.Fatal("email only")
	}
	model.SetSettingCache("PasswordRegisterEnabled", "1")
	model.SetSettingCache("RegisterEnabled", "false")
	if PasswordRegistrationEnabled() || RegistrationEnabled() {
		t.Fatal("global")
	}
}
