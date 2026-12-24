package common

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"html"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// 发信规范与网关站（easyapi-ai-api common/email*.go）保持一致：
//   - 三种通道：SMTP / Resend / Cloudflare Email Sending，后台可切换；
//   - 每封信同时带 text/plain 与 text/html（只有 HTML 的信会被反垃圾系统扣分）；
//   - 标准头部齐全：编码后的 Subject、带显示名的 From、Date、Message-ID；
//   - 所有网络 I/O 有超时；凭据与验证码不进错误信息；
//   - 请求已发出但没拿到确认时返回 ErrEmailDeliveryUnconfirmed，调用方不要盲目重发。

const (
	EmailProviderSMTP       = "smtp"
	EmailProviderResend     = "resend"
	EmailProviderCloudflare = "cloudflare"
)

// ErrEmailDisabled 发信开关没开。通知类调用方据此静默跳过，验证码接口据此给出明确提示。
var ErrEmailDisabled = errors.New("邮件服务未开通")

// ErrEmailDeliveryUnconfirmed 请求已经发给邮件服务商，但没有拿到投递确认。
var ErrEmailDeliveryUnconfirmed = errors.New("邮件服务商的投递结果尚未确认")

// EmailConfig 一份完整的发信配置，整体原子替换（同 SmsConfig）。
type EmailConfig struct {
	// Enabled 是否真实发信。关闭时验证码接口直接报「未开通」，不再假装发送成功。
	Enabled  bool
	Provider string
	// From 发件人，可写成「EasyTV <noreply@example.com>」；三种通道共用。
	From string

	SMTPHost string
	SMTPPort int
	SMTPUser string
	SMTPPass string

	ResendApiKey string

	CloudflareAccountId string
	CloudflareApiToken  string

	// WebBase 创作台地址（不带尾斜杠），邮件里的品牌链接和按钮用；为空时不输出链接。
	WebBase string
}

var emailConfig atomic.Pointer[EmailConfig]

// EmailEnvConfig 环境变量给出的基线配置（InitEnv 之后不变）。
func EmailEnvConfig() EmailConfig {
	return EmailConfig{
		Enabled:             EmailVerificationEnabled,
		Provider:            EmailProvider,
		From:                SmtpFrom,
		SMTPHost:            SmtpHost,
		SMTPPort:            SmtpPort,
		SMTPUser:            SmtpUser,
		SMTPPass:            SmtpPass,
		ResendApiKey:        ResendApiKey,
		CloudflareAccountId: CloudflareEmailAccountId,
		CloudflareApiToken:  CloudflareEmailApiToken,
	}
}

// SetEmailConfig 替换当前生效的发信配置。
func SetEmailConfig(cfg EmailConfig) {
	emailConfig.Store(&cfg)
}

// CurrentEmailConfig 当前生效的发信配置；DB 尚未加载时就是 env 基线。
func CurrentEmailConfig() EmailConfig {
	if cfg := emailConfig.Load(); cfg != nil {
		return *cfg
	}
	return EmailEnvConfig()
}

// NormalizeEmailProvider 空值按 SMTP 处理，兼容只配了 SMTP_* 的旧部署。
func NormalizeEmailProvider(provider string) string {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		return EmailProviderSMTP
	}
	return provider
}

// ValidateEmailConfig 只做本地校验，不发信。保存设置和发信前都走这里。
func ValidateEmailConfig(cfg EmailConfig) error {
	if _, err := emailSender(cfg); err != nil {
		return err
	}
	switch NormalizeEmailProvider(cfg.Provider) {
	case EmailProviderSMTP:
		if strings.TrimSpace(cfg.SMTPHost) == "" {
			return errors.New("SMTP 服务器未配置")
		}
		if cfg.SMTPPort <= 0 || cfg.SMTPPort > 65535 {
			return errors.New("SMTP 端口不正确")
		}
	case EmailProviderResend:
		if key := strings.TrimSpace(cfg.ResendApiKey); key == "" || strings.ContainsAny(key, "\r\n\x00") {
			return errors.New("Resend API Key 未配置")
		}
	case EmailProviderCloudflare:
		if id := strings.TrimSpace(cfg.CloudflareAccountId); id == "" || strings.ContainsAny(id, "/\\?#\r\n\x00 ") {
			return errors.New("Cloudflare 账户 ID 未配置")
		}
		if token := strings.TrimSpace(cfg.CloudflareApiToken); token == "" || strings.ContainsAny(token, "\r\n\x00") {
			return errors.New("Cloudflare API 令牌未配置")
		}
	default:
		return errors.New("邮件发送方式仅支持 SMTP、Resend 或 Cloudflare")
	}
	return nil
}

// emailSender 解析发件人；没写显示名时补上站点名。SMTP 通道没配发件人时退回登录账号。
func emailSender(cfg EmailConfig) (*mail.Address, error) {
	from := strings.TrimSpace(cfg.From)
	if from == "" && NormalizeEmailProvider(cfg.Provider) == EmailProviderSMTP {
		from = strings.TrimSpace(cfg.SMTPUser)
	}
	if from == "" || strings.ContainsAny(from, "\r\n\x00") {
		return nil, errors.New("发件人地址未配置")
	}
	sender, err := mail.ParseAddress(from)
	if err != nil {
		return nil, errors.New("发件人地址格式不正确")
	}
	if sender.Name == "" {
		sender.Name = SystemName
	}
	return sender, nil
}

// EmailMessage 一封邮件的内容。
type EmailMessage struct {
	HTML string
	// Text 纯文本备选部分；为空时从 HTML 降级生成。
	Text string
}

// SendEmail 发一封邮件。body 是纯文本或还没套壳的 HTML 时，会包进统一外壳（见 email_layout.go）。
// 发信开关关闭时返回 ErrEmailDisabled；EMAIL_CODE_LOG=true 或 DEBUG 模式下改为把内容打进日志，方便试用和联调。
func SendEmail(to string, subject string, body string) error {
	return SendEmailMessage(to, subject, EmailMessage{HTML: WrapEmailBody(body)})
}

// SendEmailMessage 按当前配置发信。
func SendEmailMessage(to string, subject string, message EmailMessage) error {
	cfg := CurrentEmailConfig()
	if !cfg.Enabled {
		if DebugEnabled || EmailCodeLogEnabled {
			SysLog(fmt.Sprintf("[邮件][联调模式] to=%s subject=%s\n%s", to, subject, emailPlainText(subject, message)))
			return nil
		}
		return ErrEmailDisabled
	}
	return DeliverEmail(context.Background(), cfg, to, subject, message)
}

// DeliverEmail 用给定配置发信，不看 Enabled（后台「发送测试邮件」在开启前就要能验通道）。
func DeliverEmail(ctx context.Context, cfg EmailConfig, to string, subject string, message EmailMessage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidateEmailConfig(cfg); err != nil {
		return err
	}
	sender, _ := emailSender(cfg)
	recipients, err := emailRecipients(to)
	if err != nil {
		return err
	}
	if strings.ContainsAny(subject, "\r\n\x00") {
		return errors.New("邮件标题不合法")
	}
	switch NormalizeEmailProvider(cfg.Provider) {
	case EmailProviderResend:
		return sendResendEmail(ctx, cfg, sender, recipients, subject, message)
	case EmailProviderCloudflare:
		return sendCloudflareEmail(ctx, cfg, sender, recipients, subject, message)
	}
	return sendSMTPEmail(ctx, cfg, sender, recipients, subject, message)
}

const smtpDeliveryTimeout = 30 * time.Second

func sendSMTPEmail(ctx context.Context, cfg EmailConfig, sender *mail.Address, recipients []*mail.Address, subject string, message EmailMessage) error {
	wire, err := buildSMTPMessage(sender, recipients, subject, message, generateMessageID(sender.Address))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, smtpDeliveryTimeout)
	defer cancel()
	host := strings.TrimSpace(cfg.SMTPHost)
	client, closeConn, err := newSMTPClient(ctx, host, cfg.SMTPPort)
	if err != nil {
		return err
	}
	defer closeConn()
	if cfg.SMTPUser != "" && cfg.SMTPPass != "" {
		if err = client.Auth(smtp.PlainAuth("", cfg.SMTPUser, cfg.SMTPPass, host)); err != nil {
			return err
		}
	}
	if err = client.Mail(sender.Address); err != nil {
		return err
	}
	for _, recipient := range recipients {
		if err = client.Rcpt(recipient.Address); err != nil {
			return err
		}
	}
	w, err := client.Data()
	if err != nil {
		return err
	}
	// DATA 的结束符由 Close 发出；在此之前失败，服务器手里没有完整的信，可以安全重试。
	if _, err = w.Write(wire); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err = w.Close(); err != nil {
		var rejection *textproto.Error
		if errors.As(err, &rejection) && rejection.Code >= 400 && rejection.Code < 600 {
			return err
		}
		return fmt.Errorf("%w: %v", ErrEmailDeliveryUnconfirmed, err)
	}
	if err = client.Quit(); err != nil {
		SysError(fmt.Sprintf("SMTP QUIT after successful delivery: %v", err))
	}
	return nil
}

// newSMTPClient 465 走隐式 TLS；其余端口在服务器支持时升级 STARTTLS，
// 不支持就保持明文（net/smtp 的 PlainAuth 在非 TLS 连接上会拒绝发送密码）。
func newSMTPClient(ctx context.Context, host string, port int) (*smtp.Client, func(), error) {
	dialer := net.Dialer{}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return nil, nil, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			_ = conn.Close()
			return nil, nil, err
		}
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	closeConn := func() {
		stop()
		_ = conn.Close()
	}
	tlsConfig := &tls.Config{ServerName: host}
	var smtpConn net.Conn = conn
	if port == 465 {
		smtpConn = tls.Client(conn, tlsConfig)
	}
	client, err := smtp.NewClient(smtpConn, host)
	if err != nil {
		closeConn()
		return nil, nil, err
	}
	if port != 465 {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(tlsConfig); err != nil {
				closeConn()
				return nil, nil, err
			}
		}
	}
	return client, closeConn, nil
}

func generateMessageID(address string) string {
	domain := address[strings.LastIndexByte(address, '@')+1:]
	return fmt.Sprintf("<%d.%s@%s>", time.Now().UnixNano(), GetRandomString(12), domain)
}

// emailRecipients 解析收件人；多个地址用逗号或分号分隔。
func emailRecipients(receiver string) ([]*mail.Address, error) {
	if strings.ContainsAny(receiver, "\r\n\x00") {
		return nil, errors.New("收件邮箱不合法")
	}
	if recipients, err := mail.ParseAddressList(strings.TrimSpace(receiver)); err == nil && len(recipients) > 0 {
		return recipients, nil
	}
	var recipients []*mail.Address
	for address := range strings.SplitSeq(receiver, ";") {
		parsed, err := mail.ParseAddressList(strings.TrimSpace(address))
		if err != nil || len(parsed) == 0 {
			return nil, errors.New("收件邮箱不合法")
		}
		recipients = append(recipients, parsed...)
	}
	if len(recipients) == 0 || len(recipients) > 50 {
		return nil, errors.New("收件邮箱不合法")
	}
	return recipients, nil
}

// writeSMTPHeader 只在已有的空格处折行，编码词和地址不会被拆开。
func writeSMTPHeader(b *strings.Builder, name, value string) {
	b.WriteString(name + ": ")
	lineLength := len(name) + 2
	for i, word := range strings.Split(value, " ") {
		if i > 0 {
			if lineLength+1+len(word) > 78 {
				b.WriteString("\r\n ")
				lineLength = 1
			} else {
				b.WriteByte(' ')
				lineLength++
			}
		}
		b.WriteString(word)
		lineLength += len(word)
	}
	b.WriteString("\r\n")
}

// buildSMTPMessage 输出 text/plain + text/html 两个备选部分，正文 quoted-printable 编码。
func buildSMTPMessage(sender *mail.Address, recipients []*mail.Address, subject string, message EmailMessage, messageID string) ([]byte, error) {
	if strings.ContainsAny(subject+sender.Name+sender.Address+messageID, "\r\n\x00") {
		return nil, errors.New("邮件头部不合法")
	}
	var b strings.Builder
	addresses := make([]string, len(recipients))
	for i, recipient := range recipients {
		addresses[i] = recipient.String()
	}
	writeSMTPHeader(&b, "To", strings.Join(addresses, ", "))
	writeSMTPHeader(&b, "From", sender.String())
	writeSMTPHeader(&b, "Subject", mime.BEncoding.Encode("UTF-8", subject))
	fmt.Fprintf(&b, "Date: %s\r\n", time.Now().Format(time.RFC1123Z))
	fmt.Fprintf(&b, "Message-ID: %s\r\n", messageID)
	b.WriteString("MIME-Version: 1.0\r\n")
	writer := multipart.NewWriter(&b)
	if err := writer.SetBoundary("easytv-" + GetRandomString(32)); err != nil {
		return nil, err
	}
	fmt.Fprintf(&b, "Content-Type: multipart/alternative; boundary=\"%s\"\r\n\r\n", writer.Boundary())
	for _, body := range []struct{ contentType, text string }{
		{"text/plain; charset=UTF-8", emailPlainText(subject, message)}, {"text/html; charset=UTF-8", message.HTML},
	} {
		part, err := writer.CreatePart(textproto.MIMEHeader{
			"Content-Type": {body.contentType}, "Content-Transfer-Encoding": {"quoted-printable"},
		})
		if err != nil {
			return nil, err
		}
		encoded := quotedprintable.NewWriter(part)
		if _, err := encoded.Write([]byte(body.text)); err != nil {
			return nil, err
		}
		if err := encoded.Close(); err != nil {
			return nil, err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	for line := range strings.SplitSeq(b.String(), "\r\n") {
		if len(line) > 998 {
			return nil, errors.New("邮件头部超出 SMTP 行长限制")
		}
	}
	return []byte(b.String()), nil
}

// emailPlainText 纯文本备选部分：优先用调用方给的，其次从 HTML 降级，最后用标题兜底。
func emailPlainText(subject string, message EmailMessage) string {
	if text := strings.TrimSpace(message.Text); text != "" {
		return text
	}
	if text := plainTextFromHTML(message.HTML); text != "" {
		return text
	}
	return subject
}

var htmlTagPattern = regexp.MustCompile(`(?s)<[^>]*>`)
var htmlCommentPattern = regexp.MustCompile(`(?s)<!--.*?-->`)

// plainTextFromHTML 把邮件 HTML 降级成可读的纯文本。
func plainTextFromHTML(content string) string {
	replaced := strings.NewReplacer(
		"<br>", "\n", "<br/>", "\n", "<br />", "\n",
		"</p>", "\n\n", "</div>", "\n", "</h1>", "\n\n", "</h2>", "\n\n", "</li>", "\n",
		// 统一外壳是 table 布局：单元格之间留空格、行末换行，否则「标签值」会粘在一起
		"</td>", " ", "</th>", " ", "</tr>", "\n", "</table>", "\n",
		"<hr>", "\n", "<hr/>", "\n", "<hr />", "\n",
	).Replace(content)
	replaced = htmlCommentPattern.ReplaceAllString(replaced, "")
	replaced = htmlTagPattern.ReplaceAllString(replaced, "")
	replaced = html.UnescapeString(replaced)

	lines := strings.Split(replaced, "\n")
	cleaned := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" && len(cleaned) > 0 && cleaned[len(cleaned)-1] == "" {
			continue
		}
		cleaned = append(cleaned, line)
	}
	return strings.TrimSpace(strings.Join(cleaned, "\n"))
}
