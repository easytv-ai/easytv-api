package providers

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

type imageCatalogTransport func(*http.Request) (*http.Response, error)

func (f imageCatalogTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestImageCatalogDetails(t *testing.T) {
	const primary = "https://token.easyapi.com"
	const lite = "gemini-3.1-flash-lite-image"
	const saved = `{"image":{"properties":{"size":{"type":"string","enum":["1024x1024"]}}}}`
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	status, secondaryCalls := 404, 0
	params := "null"
	http.DefaultTransport = imageCatalogTransport(func(r *http.Request) (*http.Response, error) {
		name := r.URL.Query().Get("model_name")
		if r.Header.Get("Accept-Language") != "zh-TW" {
			t.Fatal("language lost")
		}
		code, raw := status, params
		if r.URL.Host == "api.easyai.com" {
			secondaryCalls++
			if r.Header.Get("Authorization") != "" || r.URL.Path != "/pricing/detail" || len(r.URL.Query()) != 1 {
				t.Fatal("unexpected public request")
			}
			code = 200
			if strings.HasPrefix(name, "gpt-image") {
				raw = saved
			}
			if name == "gemini-3.1-flash-image" {
				name = "gemini-3.1-flash-lite"
			}
		} else if r.Header.Get("Authorization") != "Bearer fixture" {
			t.Fatal("missing primary authentication")
		}
		body := fmt.Sprintf(`{"success":true,"data":{"model_name":%q,"params":%s}}`, name, raw)
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	get := func(base, path, name string) (*GatewayModelDetail, error) {
		return catalogModelDetail(base, path, "fixture", name, "zh-TW")
	}
	d, err := get(primary, "/pricing/detail", "gpt-image-2")
	if err != nil || d.DetailSource != "easyai" || d.ParamsSource != "easyai" || string(d.Params) != saved {
		t.Fatal(d, err)
	}
	d, err = get(primary, "/pricing/detail", lite)
	if err != nil || d.Model != lite || d.ParamsSource != "compatibility" || !hasImageParams(d.Params) {
		t.Fatal(d, err)
	}
	if _, err = get(primary, "/pricing/detail", "gemini-3.1-flash-image"); err == nil {
		t.Fatal("accepted text model as image")
	}
	for _, tc := range [][3]string{{primary, "/pricing/detail", "gemini-3.1-flash-lite"}, {primary, "/custom/detail", lite}, {"https://custom.example", "/pricing/detail", lite}} {
		if _, err := get(tc[0], tc[1], tc[2]); err == nil {
			t.Fatal(tc)
		}
	}
	status = 403
	if _, err := get(primary, "/pricing/detail", lite); err == nil {
		t.Fatal("ignored permission error")
	}
	status, params = 200, saved
	d, err = get(primary, "/pricing/detail", lite)
	if err != nil || string(d.Params) != saved || secondaryCalls != 3 {
		t.Fatal(d, err, secondaryCalls)
	}
}

func TestCompatibilityImageSizes(t *testing.T) {
	for name, want := range map[string]int{"gemini-3.1-flash-lite-image": 3, "gemini-3.1-flash-image": 10, "seedream-5.0-lite": 3} {
		for _, raw := range []string{"", "null", "{}", `{"image":{"properties":{}}}`} {
			d := &GatewayModelDetail{Model: name, Params: json.RawMessage(raw)}
			completeImageParams(d)
			var categories map[string]gatewayParamCategory
			if err := json.Unmarshal(d.Params, &categories); err != nil {
				t.Fatal(err)
			}
			size := categories["image"].Properties["size"]
			if len(size.Enum) != want || rawString(size.Default) != imageSizeFor(name, "1:1", "") {
				t.Fatal(name, string(d.Params))
			}
		}
	}
}
