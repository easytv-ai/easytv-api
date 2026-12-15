package providers

import "testing"

// stubDeclaredKeys 让 schemaScalars 认为网关参数表声明了这些字段。
func stubDeclaredKeys(t *testing.T, keys ...string) {
	t.Helper()
	old := gatewayDeclaredKeys
	set := map[string]bool{}
	for _, k := range keys {
		set[k] = true
	}
	gatewayDeclaredKeys = func(string) (map[string]bool, bool) { return set, len(set) > 0 }
	t.Cleanup(func() { gatewayDeclaredKeys = old })
}

// 参数表里没声明的键一律不发；声明了但会绕过计费或带外链的键也不发。
func TestSchemaScalarsOnlyPassDeclaredKeys(t *testing.T) {
	stubDeclaredKeys(t, "negative_prompt", "seconds", "sequential_image_generation", "image_url", "thinking")
	got := schemaScalars("any-model", parseParams(`{
		"negative_prompt":"模糊","thinking":true,
		"seconds":"15","sequential_image_generation":"auto","image_url":"https://evil.example/a.png",
		"callback_url":"https://evil.example/cb","notify_url":"https://evil.example/n",
		"made_up_field":"x","size":"1920x1080","duration":5
	}`))
	if len(got) != 2 || got["negative_prompt"] != "模糊" || got["thinking"] != true {
		t.Fatalf("got %v", got)
	}
}

// 读不到参数表：只放行固定的几个无关结算的开关。
func TestSchemaScalarsFallbackWithoutParamTable(t *testing.T) {
	stubDeclaredKeys(t)
	got := schemaScalars("any-model", parseParams(`{"watermark":false,"seed":7,"enable_thinking":true,"seconds":"15","video_url":"https://x/y.mp4"}`))
	if len(got) != 2 || got["watermark"] != false || got["seed"] != float64(7) {
		t.Fatalf("got %v", got)
	}
}

func TestDeclaredParamKeys(t *testing.T) {
	keys, ok := DeclaredParamKeys([]byte(`{"basic":{"properties":{"Duration":{},"negative_prompt":{}}},"advanced":{"properties":{"seed":{}}}}`))
	if !ok || !keys["duration"] || !keys["negative_prompt"] || !keys["seed"] || len(keys) != 3 {
		t.Fatalf("keys=%v ok=%v", keys, ok)
	}
	if _, ok := DeclaredParamKeys([]byte(`{}`)); ok {
		t.Fatal("empty table should be unknown")
	}
}
