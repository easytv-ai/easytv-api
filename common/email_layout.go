package common

import (
	"fmt"
	"html"
	"regexp"
	"strings"
	"time"
)

// 全站邮件统一外壳：品牌头部 + 标题 + 正文 + 重点数字（验证码）+ 按钮 + 说明 + 页脚。
// 验证码、作品通知、生命周期提醒都走这一个壳，改视觉只改这里。
//
// 邮件客户端（Outlook / QQ 邮箱 / 163）对 CSS 支持很差：只用 table 布局 + 行内样式，
// 不用 <style>、flex、外链图片。品牌头部用文字而不是 logo 图，避免图片被拦截后头部空白。

const (
	EmailLangZh = "zh"
	EmailLangEn = "en"

	// emailLayoutMarker 标记「已经套过外壳」的 HTML，SendEmail 见到它就不再二次包裹。
	emailLayoutMarker = "<!--etv-mail-->"

	emailFontStack = "-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,'PingFang SC','Hiragino Sans GB','Microsoft YaHei',sans-serif"
	emailMonoStack = "'SF Mono',SFMono-Regular,Menlo,Consolas,'Courier New',monospace"

	emailColorInk    = "#0f172a"
	emailColorBrand  = "#0f6e8c"
	emailColorText   = "#334155"
	emailColorMuted  = "#64748b"
	emailColorFaint  = "#94a3b8"
	emailColorBorder = "#e2e8f0"
	emailColorPanel  = "#f8fafc"
	emailColorPage   = "#f1f5f9"
)

// EmailHighlight 正文下方的重点数字块。
type EmailHighlight struct {
	Label string
	Value string
	// Code 为 true 时按验证码排版：等宽、加大字距。
	Code bool
}

// EmailLayout 一封邮件的全部可变内容。除 BodyHTML / NoteHTML 外的字段都会被转义。
type EmailLayout struct {
	Lang string
	// Preheader 收件箱列表里标题后面那行预览文字；为空时不输出。
	Preheader string
	Title     string
	// BodyHTML 正文，可信 HTML（调用方负责转义其中的用户输入）。
	BodyHTML  string
	Highlight *EmailHighlight
	CTAText   string
	CTAURL    string
	// NoteHTML 分隔线下方的灰色补充说明，可信 HTML。
	NoteHTML string
}

// EmailLangFromHeader 按 Accept-Language 选邮件语言：中文或没带头发中文，其余发英文。
func EmailLangFromHeader(acceptLanguage string) string {
	lang := strings.ToLower(strings.TrimSpace(acceptLanguage))
	if lang == "" || strings.HasPrefix(lang, "zh") {
		return EmailLangZh
	}
	return EmailLangEn
}

// EmailParagraphs 把若干段纯文本转成正文段落（逐段转义）。
func EmailParagraphs(paragraphs ...string) string {
	var b strings.Builder
	for _, p := range paragraphs {
		if strings.TrimSpace(p) == "" {
			continue
		}
		b.WriteString(`<p style="margin:0 0 12px;">`)
		b.WriteString(strings.ReplaceAll(html.EscapeString(p), "\n", "<br>"))
		b.WriteString(`</p>`)
	}
	return b.String()
}

func emailButton(text, href string, small bool) string {
	padding, size := "12px 28px", "15px"
	if small {
		padding, size = "8px 18px", "13px"
	}
	return fmt.Sprintf(`<a href="%s" style="display:inline-block;background:%s;color:#ffffff;text-decoration:none;padding:%s;border-radius:999px;font-size:%s;font-weight:600;line-height:1.4;">%s</a>`,
		html.EscapeString(href), emailColorBrand, padding, size, html.EscapeString(text))
}

func emailHighlightBlock(h *EmailHighlight) string {
	if h == nil || strings.TrimSpace(h.Value) == "" {
		return ""
	}
	valueStyle := fmt.Sprintf("font-size:30px;font-weight:700;line-height:1.3;color:%s;", emailColorInk)
	if h.Code {
		valueStyle += fmt.Sprintf("font-family:%s;letter-spacing:8px;", emailMonoStack)
	}
	label := ""
	if h.Label != "" {
		label = fmt.Sprintf(`<div style="font-size:13px;color:%s;margin:0 0 6px;">%s</div>`, emailColorMuted, html.EscapeString(h.Label))
	}
	return fmt.Sprintf(`<table role="presentation" width="100%%" cellpadding="0" cellspacing="0" style="margin:20px 0 4px;"><tr><td style="background:%s;border:1px solid %s;border-radius:12px;padding:18px 20px;">%s<div style="%s">%s</div></td></tr></table>`,
		emailColorPanel, emailColorBorder, label, valueStyle, html.EscapeString(h.Value))
}

// RenderEmail 渲染完整的邮件 HTML。
func RenderEmail(l EmailLayout) string {
	zh := l.Lang != EmailLangEn
	site := html.EscapeString(SystemName)
	base := strings.TrimRight(strings.TrimSpace(CurrentEmailConfig().WebBase), "/")

	var b strings.Builder
	b.WriteString(emailLayoutMarker)
	if pre := strings.TrimSpace(l.Preheader); pre != "" {
		fmt.Fprintf(&b, `<div style="display:none;max-height:0;overflow:hidden;opacity:0;font-size:1px;line-height:1px;color:%s;">%s</div>`, emailColorPage, html.EscapeString(pre))
	}
	fmt.Fprintf(&b, `<table role="presentation" width="100%%" cellpadding="0" cellspacing="0" style="background:%s;margin:0;padding:0;"><tr><td align="center" style="padding:32px 12px;">`, emailColorPage)
	fmt.Fprintf(&b, `<table role="presentation" width="100%%" cellpadding="0" cellspacing="0" style="max-width:600px;background:#ffffff;border:1px solid %s;border-radius:16px;font-family:%s;">`, emailColorBorder, emailFontStack)

	// 头部：品牌名 + 创作台入口
	studioLink := ""
	brand := fmt.Sprintf(`<span style="font-size:20px;font-weight:700;color:%s;letter-spacing:0.2px;">%s</span>`, emailColorInk, site)
	if base != "" {
		text := "进入创作台"
		if !zh {
			text = "Open studio"
		}
		studioLink = emailButton(text, base+"/studio", true)
		brand = fmt.Sprintf(`<a href="%s" style="text-decoration:none;">%s</a>`, html.EscapeString(base), brand)
	}
	fmt.Fprintf(&b, `<tr><td style="padding:24px 32px 20px;border-bottom:1px solid %s;"><table role="presentation" width="100%%" cellpadding="0" cellspacing="0"><tr><td align="left" style="vertical-align:middle;">%s</td><td align="right" style="vertical-align:middle;">%s</td></tr></table></td></tr>`,
		emailColorBorder, brand, studioLink)

	// 正文
	fmt.Fprintf(&b, `<tr><td style="padding:28px 32px 8px;font-size:15px;line-height:1.75;color:%s;">`, emailColorText)
	if l.Title != "" {
		fmt.Fprintf(&b, `<h1 style="margin:0 0 16px;font-size:20px;line-height:1.4;font-weight:700;color:%s;">%s</h1>`, emailColorInk, html.EscapeString(l.Title))
	}
	b.WriteString(l.BodyHTML)
	b.WriteString(emailHighlightBlock(l.Highlight))
	if l.CTAText != "" && l.CTAURL != "" {
		fmt.Fprintf(&b, `<p style="margin:24px 0 8px;">%s</p>`, emailButton(l.CTAText, l.CTAURL, false))
	}
	b.WriteString(`</td></tr>`)

	if note := strings.TrimSpace(l.NoteHTML); note != "" {
		fmt.Fprintf(&b, `<tr><td style="padding:8px 32px 0;"><div style="border-top:1px solid %s;padding:16px 0 0;font-size:13px;line-height:1.7;color:%s;">%s</div></td></tr>`,
			emailColorBorder, emailColorMuted, note)
	}
	b.WriteString(`<tr><td style="height:24px;line-height:24px;font-size:0;">&nbsp;</td></tr>`)

	// 页脚
	footer := "本邮件为系统邮件，请勿回复。"
	if !zh {
		footer = "This is an automated message. Please do not reply."
	}
	fmt.Fprintf(&b, `<tr><td style="background:%s;border-top:1px solid %s;border-radius:0 0 16px 16px;padding:20px 32px;font-size:12px;line-height:1.7;color:%s;"><div style="color:%s;">%s</div><div style="margin-top:6px;">&copy; %d %s</div></td></tr>`,
		emailColorPanel, emailColorBorder, emailColorFaint, emailColorMuted, footer, time.Now().Year(), site)

	b.WriteString(`</table></td></tr></table>`)
	return b.String()
}

// VerificationCodeEmail 验证码邮件：标题 + 一句说明 + 验证码 + 有效期与安全提示。
// 调用方已按语言选好 title / intro / ignoreNote；有效期一句在这里统一拼。
func VerificationCodeEmail(lang, title, intro, ignoreNote, code string) string {
	label := "验证码"
	valid := fmt.Sprintf("验证码 %d 分钟内有效，请勿转发或告诉他人。", VerificationValidMinutes)
	if lang == EmailLangEn {
		label = "Verification code"
		valid = fmt.Sprintf("This code expires in %d minutes. Do not share it with anyone.", VerificationValidMinutes)
	}
	return RenderEmail(EmailLayout{
		Lang:      lang,
		Preheader: fmt.Sprintf("%s: %s", label, code),
		Title:     title,
		BodyHTML:  EmailParagraphs(intro),
		Highlight: &EmailHighlight{Label: label, Value: code, Code: true},
		NoteHTML:  html.EscapeString(valid) + "<br>" + html.EscapeString(ignoreNote),
	})
}

// emailHTMLTagPattern 判断正文是否已经是 HTML：只认真正的标签，纯文本里的 "a<b" 不算。
var emailHTMLTagPattern = regexp.MustCompile(`</?[a-zA-Z][^<>]*>`)

// WrapEmailBody 给还没套壳的正文包上统一外壳。不含 HTML 标签时按纯文本处理：转义并保留换行。
func WrapEmailBody(content string) string {
	if strings.HasPrefix(content, emailLayoutMarker) {
		return content
	}
	body := content
	if !emailHTMLTagPattern.MatchString(content) {
		body = strings.ReplaceAll(html.EscapeString(content), "\n", "<br>")
	}
	return RenderEmail(EmailLayout{
		BodyHTML: `<div style="margin:0 0 12px;word-break:break-word;">` + body + `</div>`,
	})
}
