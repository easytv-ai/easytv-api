package providers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"easytv-api/model"
)

// 网关创建返回 task_id，查询将 OpenAI data 数组展开到 images。
func TestImageTaskContract(t *testing.T) {
	cases := []struct {
		raw, id, status string
		progress        int
	}{
		{`{"code":"success","data":{"task_id":"a","id":33,"status":"QUEUED"}}`, "a", videoStatusQueued, 0},
		{`{"code":"success","data":{"task_id":"a","status":"IN_PROGRESS","progress":"42%"}}`, "a", videoStatusRunning, 42},
		{`{"code":"success","data":{"task_id":"a","status":"FAILURE","fail_reason":"busy"}}`, "a", videoStatusFailed, 0},
		{`{"code":200,"data":{"task_id":"a","status":"SUCCESS","images":[{"url":"https://example.test/result.png"}]}}`, "a", videoStatusSucceeded, 0},
	}
	for _, tc := range cases {
		s, err := parseImageTask([]byte(tc.raw))
		if err != nil || s.TaskId != tc.id || s.Status != tc.status || s.Progress != tc.progress || s.Status == videoStatusSucceeded && s.Url == "" {
			t.Fatalf("%+v: %v", s, err)
		}
	}
	for _, raw := range []string{`{"data":{"id":4}}`, `{"code":"error","data":{"task_id":"a"}}`, `{}`} {
		if _, err := parseImageTask([]byte(raw)); err == nil {
			t.Fatal(raw)
		}
	}
}

func TestAsyncImageEditReceipt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/images/tasks" || r.Method != "POST" {
			t.Errorf("unexpected request %s", r.URL)
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Error(err)
			return
		}
		if len(r.MultipartForm.File["image[]"]) != 2 || len(r.MultipartForm.File["mask"]) != 1 || r.FormValue("quality") != "high" {
			t.Error("incomplete edit")
		}
		w.Header().Set("X-EasyAPI-Request-Id", "edit-create")
		fmt.Fprint(w, `{"code":"success","data":{"task_id":"edit","status":"QUEUED"}}`)
	}))
	defer srv.Close()
	p := NewEasyAPIProvider(srv.URL, "", nil)
	file := ImageFile{Name: "a.png", Data: pngHeader}
	buf, ct, err := editBody("gpt-image-2", "edit", "", "high", []ImageFile{file, file}, &file, nil)
	if err != nil {
		t.Fatal(err)
	}
	var receipt mediaReceipt
	_, err = p.doWithReceipt(context.Background(), p.client, "POST", "/v1/images/tasks", buf, ct, &receipt)
	if err != nil || receipt.requestID != "edit-create" {
		t.Fatal(receipt, err)
	}
}

func TestUncertainMediaSubmissionNeverReplayed(t *testing.T) {
	for _, path := range []string{"/v1/images/tasks", "/v1/videos"} {
		for _, status := range []int{0, 307, 308, 502, 503, 504} {
			p := NewEasyAPIProvider("https://gateway.test", "", nil)
			calls := 0
			p.client.Transport = streamTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if status == 0 {
					return nil, errors.New("disconnect after acceptance")
				}
				return &http.Response{StatusCode: status, Header: http.Header{"Location": {"/other"}}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
			})
			var receipt mediaReceipt
			_, err := p.doWithReceipt(context.Background(), p.client, "POST", path, strings.NewReader("{}"), "application/json", &receipt)
			if err == nil || calls != 1 || !receipt.sent || receipt.status != status {
				t.Fatal(path, status, calls, receipt)
			}
		}
	}
}

func TestDeliveryRejectsMismatchedResult(t *testing.T) {
	p := NewEasyAPIProvider("https://gateway.test", "", nil)
	p.client.Transport = streamTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":{"task_id":"other","status":"SUCCESS","images":[{"url":"wrong"}]}}`))}, nil
	})
	for _, kind := range []string{"image", "video"} {
		if _, err := p.checkMedia(&model.GenerationTask{Type: kind, ProviderTaskId: "wanted"}); err == nil {
			t.Fatal(kind)
		}
	}
}

func TestDeliveryRejectsDamagedMedia(t *testing.T) {
	p := NewEasyAPIProvider("https://gateway.test", "", nil)
	for _, b64 := range []string{"invalid!", "iVBORw0KGgoAAAAA", "PGh0bWw+ZXJyb3I8L2h0bWw+"} {
		if _, _, err := p.downloadMedia(&model.GenerationTask{Id: 9, Type: "image"}, mediaState{Base64: b64}); err == nil {
			t.Fatal("charged bad image")
		}
	}
	for _, data := range []string{"\x00\x00\x00\x08ftyp", "\x00\x00\x00\x0cmoov....\x00\x00\x00\xffmdat..."} {
		if completeMP4(bytes.NewReader([]byte(data)), int64(len(data))) {
			t.Fatal("accepted truncated video")
		}
	}
}

func TestDeliveryChargeMatchesGatewayReceipt(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		points    int
	}{
		{"image", `{"id":"abc","model":"fixture","quota":2500,"total_cost":0.005}`, 1},
		{"happywan", `{"id":"abc","quota":215892,"total_cost":0.431784}`, 79},
		{"exact", `{"id":"abc","quota":200000,"total_cost":0.4}`, 73},
		{"zero", `{"id":"abc","quota":0,"total_cost":0}`, 0},
		{"missing", `{"id":"abc","quota":0}`, -1},
		{"wrongID", `{"id":"another","total_cost":0.02}`, -1},
		{"wrongModel", `{"id":"abc","model":"other","total_cost":0.02}`, -1},
		{"negative", `{"id":"abc","total_cost":-0.01}`, -1},
		{"noQuotaZero", `{"id":"abc","total_cost":0}`, -1},
		{"badZero", `{"id":"abc","quota":999,"total_cost":0}`, -1},
		{"badPositive", `{"id":"abc","quota":0,"total_cost":0.02}`, -1},
		{"noReceipt", `null`, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := NewEasyAPIProvider("https://gateway.test", "fixture", nil)
			p.client.Transport = streamTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method != "GET" || r.URL.RequestURI() != "/v1/generation?id=abc" || r.Header.Get("Authorization") != "Bearer fixture" {
					t.Fatalf("wrong invoice endpoint %s", r.URL)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":` + tc.raw + `}`))}, nil
			})
			b := p.deliveryCharge(&model.GenerationTask{ProviderRequestId: "abc", Model: "fixture", DeliveryUSDRate: 7.3})
			if tc.points < 0 && b != nil || tc.points >= 0 && (b == nil || b.Points != tc.points) {
				t.Fatalf("bill=%+v, want %d", b, tc.points)
			}
		})
	}
}

func TestActiveDeadlineIsBounded(t *testing.T) {
	t.Setenv("TASK_GATEWAY_ACTIVE_MINUTES", "60")
	if activeDeadline(100, 200) != 500 || activeDeadline(100, 3699) != 3700 || activeDeadline(100, 3800) > 3800 || activeDeadline(0, 200) != 200 {
		t.Fatal("renewal exceeded absolute deadline")
	}
	t.Setenv("TASK_GATEWAY_ACTIVE_MINUTES", "0")
	if activeDeadline(100, 200) != 200 {
		t.Fatal("renewal disabled")
	}
}
