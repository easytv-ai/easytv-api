package common

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/mail"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

// Resend 与 Cloudflare Email Sending 两个 HTTP 发信通道。
// 服务商返回的具体原因（域名未验证、密钥无效、超配额）只进服务端日志：
// 错误信息可能原样回给请求验证码的人。

var emailHTTPClient = &http.Client{
	Timeout: 20 * time.Second,
	CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// 测试里替换成 httptest 地址。
var (
	resendEmailEndpoint    = "https://api.resend.com/emails"
	cloudflareEmailAPIBase = "https://api.cloudflare.com/client/v4"
)

// postEmailJSON 发出请求并返回响应体（最多 16KB）。
// 请求已经写出后的失败按「投递未确认」处理：对方可能已经收下这封信。
func postEmailJSON(ctx context.Context, provider, endpoint, token string, payload []byte) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, fmt.Errorf("%s 请求失败", provider)
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	req.Header.Set("Content-Type", "application/json")
	var wroteRequest atomic.Bool
	trace := &httptrace.ClientTrace{
		WroteHeaders: func() { wroteRequest.Store(true) },
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				wroteRequest.Store(true)
			}
		},
	}
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
	resp, err := emailHTTPClient.Do(req)
	if err != nil {
		SysError(fmt.Sprintf("%s request failed: error=%v", provider, err))
		if wroteRequest.Load() {
			return 0, nil, fmt.Errorf("%s 请求失败: %w", provider, ErrEmailDeliveryUnconfirmed)
		}
		if ctx.Err() != nil {
			return 0, nil, ctx.Err()
		}
		return 0, nil, fmt.Errorf("%s 请求失败", provider)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16384))
	return resp.StatusCode, body, nil
}

func emailAddresses(recipients []*mail.Address) []string {
	to := make([]string, len(recipients))
	for i, recipient := range recipients {
		to[i] = recipient.Address
	}
	return to
}

// API contract: https://resend.com/docs/api-reference/emails/send-email
func sendResendEmail(ctx context.Context, cfg EmailConfig, sender *mail.Address, recipients []*mail.Address, subject string, message EmailMessage) error {
	payload, err := Marshal(struct {
		From    string   `json:"from"`
		To      []string `json:"to"`
		Subject string   `json:"subject"`
		HTML    string   `json:"html"`
		Text    string   `json:"text"`
	}{sender.String(), emailAddresses(recipients), subject, message.HTML, emailPlainText(subject, message)})
	if err != nil {
		return errors.New("Resend 请求失败")
	}
	status, body, err := postEmailJSON(ctx, "Resend", resendEmailEndpoint, cfg.ResendApiKey, payload)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		var failure struct {
			Name    string `json:"name"`
			Message string `json:"message"`
		}
		_ = Unmarshal(body, &failure)
		SysError(fmt.Sprintf("Resend rejected the email: status=%d name=%q message=%q", status, failure.Name, failure.Message))
		return fmt.Errorf("Resend 发信失败（HTTP %d）", status)
	}
	var result struct {
		ID string `json:"id"`
	}
	if err := Unmarshal(body, &result); err != nil || strings.TrimSpace(result.ID) == "" {
		return fmt.Errorf("Resend 返回内容无法识别: %w", ErrEmailDeliveryUnconfirmed)
	}
	return nil
}

type cloudflareEmailAddress struct {
	Address string `json:"address"`
	Name    string `json:"name,omitempty"`
}

// API contract: https://developers.cloudflare.com/email-service/api/send-emails/rest-api/
func sendCloudflareEmail(ctx context.Context, cfg EmailConfig, sender *mail.Address, recipients []*mail.Address, subject string, message EmailMessage) error {
	to := emailAddresses(recipients)
	payload, err := Marshal(struct {
		From    cloudflareEmailAddress `json:"from"`
		To      []string               `json:"to"`
		Subject string                 `json:"subject"`
		HTML    string                 `json:"html"`
		Text    string                 `json:"text"`
	}{cloudflareEmailAddress{Address: sender.Address, Name: sender.Name}, to, subject, message.HTML, emailPlainText(subject, message)})
	if err != nil {
		return errors.New("Cloudflare 请求失败")
	}
	endpoint := cloudflareEmailAPIBase + "/accounts/" + url.PathEscape(strings.TrimSpace(cfg.CloudflareAccountId)) + "/email/sending/send"
	status, body, err := postEmailJSON(ctx, "Cloudflare", endpoint, cfg.CloudflareApiToken, payload)
	if err != nil {
		return err
	}
	var result struct {
		Success bool `json:"success"`
		Errors  []struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
		Result struct {
			MessageID        string   `json:"message_id"`
			PermanentBounces []string `json:"permanent_bounces"`
		} `json:"result"`
	}
	decodeErr := Unmarshal(body, &result)
	if status < 200 || status >= 300 || (decodeErr == nil && !result.Success) {
		code, reason := 0, ""
		if len(result.Errors) > 0 {
			code, reason = result.Errors[0].Code, result.Errors[0].Message
		}
		SysError(fmt.Sprintf("Cloudflare rejected the email: status=%d code=%d message=%q", status, code, reason))
		return fmt.Errorf("Cloudflare 发信失败（HTTP %d）", status)
	}
	if decodeErr != nil || strings.TrimSpace(result.Result.MessageID) == "" {
		return fmt.Errorf("Cloudflare 返回内容无法识别: %w", ErrEmailDeliveryUnconfirmed)
	}
	if len(result.Result.PermanentBounces) >= len(to) {
		return errors.New("Cloudflare 发信失败（收件地址被退回）")
	}
	return nil
}
