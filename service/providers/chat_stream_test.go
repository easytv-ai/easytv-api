package providers

import (
	"strings"
	"testing"
)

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
