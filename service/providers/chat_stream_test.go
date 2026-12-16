package providers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"easytv-api/service"
)

func TestChatStreamFallbackOnlyOnUnsupportedStream(t *testing.T) {
	for _, status := range []int{400, 503} {
		calls := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if body["stream"] == true {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"error":{"message":"stream not supported"}}`)
				return
			}
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ready"}}]}`)
		}))
		p := EasyAPIProvider{baseUrl: server.URL, client: server.Client()}
		out, err := p.ChatStreamContext(context.Background(), "test", "prompt", service.ChatParams{}, nil, nil)
		server.Close()
		if status == 400 && (err != nil || calls != 2 || out != "ready") || status == 503 && (err == nil || calls != 1) {
			t.Fatalf("status=%d calls=%d err=%v out=%q", status, calls, err, out)
		}
	}
}

func TestChatStreamStopIncludesLastDelta(t *testing.T) {
	body := "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\ndata: invalid\n"
	got, err := readChatSSE(strings.NewReader(body), nil)
	if got != "done" || err != nil {
		t.Fatalf("got=%q err=%v", got, err)
	}
}

func TestChatStreamRejectsPartialAnswers(t *testing.T) {
	for reason, target := range map[string]error{"length": service.ErrChatTruncated, "content_filter": service.ErrChatFiltered} {
		body := `{"choices":[{"finish_reason":"` + reason + `","message":{"content":"partial"}}]}`
		if _, err := finishChatJSON([]byte(body), nil); !errors.Is(err, target) {
			t.Fatalf("JSON %s: %v", reason, err)
		}
		if _, err := readChatSSE(strings.NewReader("data: "+body+"\n"), nil); !errors.Is(err, target) {
			t.Fatalf("SSE %s: %v", reason, err)
		}
	}
	if _, err := readChatSSE(strings.NewReader(`data: {"error":{"message":"upstream failure"}}`), nil); err == nil {
		t.Fatal("不能把错误事件当作模型的空白回答")
	}
}

func TestReadChatSSESplitsReasonAndContent(t *testing.T) {
	body := strings.Join([]string{
		`data: {"choices":[{"delta":{"reasoning_content":"先看"}}]}`,
		`data: {"choices":[{"delta":{"reasoning_content":"画布","content":"{\"thought\":\""}}]}`,
		`data: {"choices":[{"delta":{"content":"猫"}}]}`,
		`data: [DONE]`,
		``,
	}, "\n")
	var reason, content string
	got, err := readChatSSE(strings.NewReader(body), func(r, c string) {
		reason += r
		content += c
	})
	if err != nil {
		t.Fatal(err)
	}
	if reason != "先看画布" {
		t.Fatalf("reason = %q", reason)
	}
	if got != `{"thought":"猫` && content != `{"thought":"猫` {
		t.Fatalf("content = %q / %q", got, content)
	}
}
