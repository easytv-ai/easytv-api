package common

import (
	"bufio"
	"context"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"strings"
	"testing"
)

func withEmailConfig(t *testing.T, cfg EmailConfig) {
	t.Helper()
	prev := emailConfig.Load()
	SetEmailConfig(cfg)
	t.Cleanup(func() { emailConfig.Store(prev) })
}

// fakeSMTPServer 只讲够发一封信的 SMTP（无 TLS、无认证），返回端口和收到的 DATA。
func fakeSMTPServer(t *testing.T) (int, <-chan string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	got := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		r := bufio.NewReader(conn)
		say := func(line string) { _, _ = io.WriteString(conn, line+"\r\n") }
		say("220 fake ESMTP")
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			switch cmd := strings.ToUpper(strings.TrimSpace(line)); {
			case strings.HasPrefix(cmd, "EHLO"):
				say("250 fake")
			case cmd == "DATA":
				say("354 go ahead")
				var data strings.Builder
				for {
					l, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if l == ".\r\n" {
						break
					}
					data.WriteString(l)
				}
				got <- data.String()
				say("250 queued")
			case cmd == "QUIT":
				say("221 bye")
				return
			default:
				say("250 ok")
			}
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, got
}

func TestDeliverEmailSMTPSendsBothParts(t *testing.T) {
	port, got := fakeSMTPServer(t)
	cfg := EmailConfig{Provider: "smtp", From: "noreply@easytv.test", SMTPHost: "127.0.0.1", SMTPPort: port}
	html := VerificationCodeEmail(EmailLangZh, "邮箱验证", "请输入以下验证码：", "如果不是本人操作，请忽略本邮件。", "482913")
	if err := DeliverEmail(context.Background(), cfg, "user@example.com", "EasyTV 邮箱验证码", EmailMessage{HTML: html}); err != nil {
		t.Fatalf("deliver: %v", err)
	}
	msg, err := mail.ReadMessage(strings.NewReader(<-got))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	subject, _ := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
	if subject != "EasyTV 邮箱验证码" {
		t.Fatalf("subject = %q", subject)
	}
	from, err := mail.ParseAddress(msg.Header.Get("From"))
	if err != nil || from.Name != SystemName || from.Address != "noreply@easytv.test" {
		t.Fatalf("from = %q (%v)", msg.Header.Get("From"), err)
	}
	if msg.Header.Get("Message-ID") == "" || msg.Header.Get("Date") == "" {
		t.Fatal("missing Message-ID or Date")
	}
	mediaType, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/alternative" {
		t.Fatalf("content type = %q (%v)", msg.Header.Get("Content-Type"), err)
	}
	parts := map[string]string{}
	reader := multipart.NewReader(msg.Body, params["boundary"])
	for {
		part, err := reader.NextRawPart()
		if err != nil {
			break
		}
		body, _ := io.ReadAll(quotedprintable.NewReader(part))
		kind, _, _ := mime.ParseMediaType(part.Header.Get("Content-Type"))
		parts[kind] = string(body)
	}
	for _, kind := range []string{"text/plain", "text/html"} {
		if !strings.Contains(parts[kind], "482913") {
			t.Fatalf("%s part has no code: %q", kind, parts[kind])
		}
	}
	if strings.Contains(parts["text/plain"], "<") {
		t.Fatalf("plain part still has markup: %q", parts["text/plain"])
	}
}

func TestSendEmailMessageDisabled(t *testing.T) {
	withEmailConfig(t, EmailConfig{Enabled: false})
	prev := DebugEnabled
	t.Cleanup(func() { DebugEnabled = prev })

	DebugEnabled = false
	if err := SendEmailMessage("user@example.com", "s", EmailMessage{HTML: "x"}); !errors.Is(err, ErrEmailDisabled) {
		t.Fatalf("want ErrEmailDisabled, got %v", err)
	}
	DebugEnabled = true
	if err := SendEmailMessage("user@example.com", "s", EmailMessage{HTML: "x"}); err != nil {
		t.Fatalf("debug mode should log instead of failing: %v", err)
	}
}

func TestValidateEmailConfig(t *testing.T) {
	cases := []struct {
		name string
		cfg  EmailConfig
		ok   bool
	}{
		{"smtp ok", EmailConfig{From: "a@b.com", SMTPHost: "smtp.b.com", SMTPPort: 465}, true},
		{"smtp falls back to account as sender", EmailConfig{SMTPUser: "a@b.com", SMTPHost: "smtp.b.com", SMTPPort: 465}, true},
		{"smtp without host", EmailConfig{From: "a@b.com", SMTPPort: 465}, false},
		{"no sender", EmailConfig{Provider: "resend", ResendApiKey: "re_x"}, false},
		{"resend without key", EmailConfig{Provider: "resend", From: "a@b.com"}, false},
		{"cloudflare ok", EmailConfig{Provider: "cloudflare", From: "a@b.com", CloudflareAccountId: "acc", CloudflareApiToken: "tok"}, true},
		{"cloudflare bad account", EmailConfig{Provider: "cloudflare", From: "a@b.com", CloudflareAccountId: "a/b", CloudflareApiToken: "tok"}, false},
		{"unknown provider", EmailConfig{Provider: "pigeon", From: "a@b.com"}, false},
		{"sender header injection", EmailConfig{From: "a@b.com\r\nBcc: x@y.com", SMTPHost: "h", SMTPPort: 25}, false},
	}
	for _, tc := range cases {
		if err := ValidateEmailConfig(tc.cfg); (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok = %v", tc.name, err, tc.ok)
		}
	}
}

func TestDeliverEmailResend(t *testing.T) {
	var auth string
	var payload struct {
		From    string   `json:"from"`
		To      []string `json:"to"`
		Subject string   `json:"subject"`
		HTML    string   `json:"html"`
		Text    string   `json:"text"`
	}
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		_ = Unmarshal(body, &payload)
		w.WriteHeader(status)
		if status == http.StatusOK {
			_, _ = io.WriteString(w, `{"id":"msg_1"}`)
		} else {
			_, _ = io.WriteString(w, `{"name":"validation_error","message":"domain is not verified"}`)
		}
	}))
	defer srv.Close()
	prev := resendEmailEndpoint
	resendEmailEndpoint = srv.URL
	t.Cleanup(func() { resendEmailEndpoint = prev })

	cfg := EmailConfig{Provider: "resend", From: "EasyTV <noreply@easytv.test>", ResendApiKey: "re_test"}
	if err := DeliverEmail(context.Background(), cfg, "user@example.com", "标题", EmailMessage{HTML: "<p>你好</p>"}); err != nil {
		t.Fatalf("deliver: %v", err)
	}
	if auth != "Bearer re_test" || len(payload.To) != 1 || payload.To[0] != "user@example.com" || payload.Text != "你好" {
		t.Fatalf("unexpected request: auth=%q payload=%+v", auth, payload)
	}

	status = http.StatusForbidden
	err := DeliverEmail(context.Background(), cfg, "user@example.com", "标题", EmailMessage{HTML: "<p>你好</p>"})
	if err == nil || strings.Contains(err.Error(), "domain is not verified") {
		t.Fatalf("provider reason must stay in server log, got %v", err)
	}
}

func TestDeliverEmailCloudflare(t *testing.T) {
	var path string
	response := `{"success":true,"result":{"message_id":"m1"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		_, _ = io.WriteString(w, response)
	}))
	defer srv.Close()
	prev := cloudflareEmailAPIBase
	cloudflareEmailAPIBase = srv.URL
	t.Cleanup(func() { cloudflareEmailAPIBase = prev })

	cfg := EmailConfig{Provider: "cloudflare", From: "noreply@easytv.test", CloudflareAccountId: "acc123", CloudflareApiToken: "tok"}
	if err := DeliverEmail(context.Background(), cfg, "user@example.com", "s", EmailMessage{HTML: "<p>x</p>"}); err != nil {
		t.Fatalf("deliver: %v", err)
	}
	if path != "/accounts/acc123/email/sending/send" {
		t.Fatalf("path = %q", path)
	}
	response = `{"success":true,"result":{"message_id":"m1","permanent_bounces":["user@example.com"]}}`
	if err := DeliverEmail(context.Background(), cfg, "user@example.com", "s", EmailMessage{HTML: "<p>x</p>"}); err == nil {
		t.Fatal("bounced recipient should fail")
	}
	response = `{"success":false,"errors":[{"code":10000,"message":"auth"}]}`
	if err := DeliverEmail(context.Background(), cfg, "user@example.com", "s", EmailMessage{HTML: "<p>x</p>"}); err == nil {
		t.Fatal("success=false should fail")
	}
}

func TestWrapEmailBody(t *testing.T) {
	wrapped := WrapEmailBody("第一行\na<b & c")
	if !strings.HasPrefix(wrapped, emailLayoutMarker) || !strings.Contains(wrapped, "第一行<br>a&lt;b &amp; c") {
		t.Fatalf("plain text should be escaped and wrapped: %q", wrapped)
	}
	if WrapEmailBody(wrapped) != wrapped {
		t.Fatal("already wrapped content must not be wrapped twice")
	}
	if !strings.Contains(WrapEmailBody("<p>已是 HTML</p>"), "<p>已是 HTML</p>") {
		t.Fatal("html body should be kept as is")
	}
}

func TestEmailLangFromHeader(t *testing.T) {
	for header, want := range map[string]string{"": EmailLangZh, "zh-CN,zh;q=0.9": EmailLangZh, "en-US": EmailLangEn, "ja": EmailLangEn} {
		if got := EmailLangFromHeader(header); got != want {
			t.Errorf("%q → %q, want %q", header, got, want)
		}
	}
}
