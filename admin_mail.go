//go:build !slimagent

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"wanctl/internal/apppaths"
	"wanctl/internal/relay/contact"
)

const (
	defaultNotifyMailSubject = "wanctl v0.32 遥测与隐私说明 · Telemetry & Privacy Notice"
	defaultNotifyMailPace    = 200 * time.Millisecond
	notifyMailSendTimeout    = 15 * time.Second
)

var campaignIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

type confirmedRecipient struct {
	Namespace string `json:"namespace"`
	Provider  string `json:"provider,omitempty"`
	Subject   string `json:"subject,omitempty"`
	Name      string `json:"name"`
	Email     string `json:"email,omitempty"`
	Address   string `json:"address,omitempty"`
}

func (r confirmedRecipient) recipientEmail() string {
	if r.Email != "" {
		return r.Email
	}
	return r.Address
}

type confirmedContactsResponse struct {
	Recipients []confirmedRecipient `json:"recipients"`
}

type notifyMailContent struct {
	Subject string
	Text    string
	HTML    string
}

type notifyMailSender interface {
	Send(to string, m notifyMailContent) error
}

type notifySMTPSender struct {
	addr      string
	user      string
	password  string
	from      string
	tlsConfig *tls.Config // optional override for tests; nil uses ServerName=host & TLS>=1.2
}

type ledgerKey struct {
	Namespace string
	Email     string
}

type mailLedgerEntry struct {
	Campaign  string    `json:"campaign"`
	Namespace string    `json:"namespace"`
	Email     string    `json:"email"`
	Status    string    `json:"status"`
	SentAt    time.Time `json:"sent_at"`
	Error     string    `json:"error,omitempty"`
}

type notifyEmailRunner struct {
	out           io.Writer
	fetchContacts func(secretEnv string) ([]confirmedRecipient, error)
	newSender     func(addr, user, password, from string) notifyMailSender
	pace          time.Duration
	now           func() time.Time
}

var ledgerInProcMu sync.Mutex

func defaultNotifyEmailRunner(out io.Writer) *notifyEmailRunner {
	if out == nil {
		out = os.Stdout
	}
	return &notifyEmailRunner{
		out: out,
		fetchContacts: func(secretEnv string) ([]confirmedRecipient, error) {
			var resp confirmedContactsResponse
			var err error
			if secretEnv == "" || secretEnv == "WANCTL_ADMIN_SECRET" {
				err = adminCall(http.MethodGet, "/admin/contact-emails/confirmed", nil, &resp)
			} else {
				err = adminCallWithSecretEnv(secretEnv, http.MethodGet, "/admin/contact-emails/confirmed", nil, &resp)
			}
			if err != nil {
				return nil, err
			}
			return resp.Recipients, nil
		},
		newSender: func(addr, user, password, from string) notifyMailSender {
			return &notifySMTPSender{
				addr:     addr,
				user:     user,
				password: password,
				from:     from,
			}
		},
		pace: defaultNotifyMailPace,
		now:  func() time.Time { return time.Now().UTC() },
	}
}

func cmdAdminNotifyEmail(args []string) error {
	return defaultNotifyEmailRunner(os.Stdout).run(context.Background(), args)
}

func (r *notifyEmailRunner) run(ctx context.Context, args []string) error {
	fs := contFlagSet("admin notify-email")
	fs.SetOutput(r.out)
	campaign := fs.String("campaign", "", "campaign identifier (required, e.g. telemetry-v0.32)")
	subject := fs.String("subject", "", "email subject (defaults to privacy notice subject)")
	bodyFile := fs.String("body-file", "", "path to UTF-8 plain-text email body (defaults to privacy notice template)")
	dryRun := fs.Bool("dry-run", true, "preview recipients and ledger state without sending (default true)")
	send := fs.Bool("send", false, "transmit emails via SMTP (overrides default --dry-run)")
	ledgerPath := fs.String("ledger", "", "sent-ledger JSONL path (defaults to <config>/email-campaign-<campaign>.jsonl)")
	relaySecretEnv := fs.String("relay-secret-env", "WANCTL_ADMIN_SECRET", "environment variable holding the relay admin secret")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}

	dryRunSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "dry-run" {
			dryRunSet = true
		}
	})
	if dryRunSet && *dryRun && *send {
		return fmt.Errorf("cannot specify both --dry-run and --send")
	}
	if dryRunSet && !*dryRun && !*send {
		return fmt.Errorf("pass --send to transmit emails (default is --dry-run)")
	}
	isSend := *send

	camp := strings.TrimSpace(*campaign)
	if !campaignIDPattern.MatchString(camp) {
		return fmt.Errorf("--campaign is required and must match %s", campaignIDPattern.String())
	}

	subj := strings.TrimSpace(*subject)
	if subj == "" {
		subj = defaultNotifyMailSubject
	}
	if err := validateHeaderText(subj, "subject"); err != nil {
		return err
	}

	var customBody string
	if strings.TrimSpace(*bodyFile) != "" {
		raw, err := os.ReadFile(strings.TrimSpace(*bodyFile))
		if err != nil {
			return fmt.Errorf("read --body-file: %w", err)
		}
		if !utf8.Valid(raw) {
			return fmt.Errorf("--body-file must be valid UTF-8 text")
		}
		customBody = strings.TrimSpace(strings.ReplaceAll(string(raw), "\r\n", "\n"))
		if customBody == "" {
			return fmt.Errorf("--body-file is empty")
		}
	}

	secretEnv := strings.TrimSpace(*relaySecretEnv)
	if secretEnv == "" || strings.ContainsAny(secretEnv, "=\r\n\t ") {
		return fmt.Errorf("invalid --relay-secret-env %q", *relaySecretEnv)
	}

	ledger := strings.TrimSpace(*ledgerPath)
	if ledger == "" {
		cfgDir, err := apppaths.ConfigDir()
		if err != nil {
			return fmt.Errorf("resolve config dir: %w", err)
		}
		ledger = filepath.Join(cfgDir, "email-campaign-"+camp+".jsonl")
	}

	var sender notifyMailSender
	var smtpPassword string
	if isSend {
		smtpAddr := strings.TrimSpace(os.Getenv("WANCTL_SMTP_ADDR"))
		smtpUser := strings.TrimSpace(os.Getenv("WANCTL_SMTP_USER"))
		smtpPassword = os.Getenv("WANCTL_SMTP_PASSWORD")
		mailFrom := strings.TrimSpace(os.Getenv("WANCTL_MAIL_FROM"))

		var missing []string
		if smtpAddr == "" {
			missing = append(missing, "WANCTL_SMTP_ADDR")
		}
		if smtpUser == "" {
			missing = append(missing, "WANCTL_SMTP_USER")
		}
		if smtpPassword == "" {
			missing = append(missing, "WANCTL_SMTP_PASSWORD")
		}
		if mailFrom == "" {
			missing = append(missing, "WANCTL_MAIL_FROM")
		}
		if len(missing) > 0 {
			return fmt.Errorf("missing SMTP configuration for --send: %s", strings.Join(missing, ", "))
		}
		if err := validateSMTPConfig(smtpAddr, mailFrom); err != nil {
			return err
		}
		sender = r.newSender(smtpAddr, smtpUser, smtpPassword, mailFrom)
	}

	recipients, err := r.fetchContacts(secretEnv)
	if err != nil {
		return redactSecretErr(err, os.Getenv(secretEnv), smtpPassword)
	}

	// Validate and deduplicate all recipients by (namespace, lower(email))
	// upfront before sending anything so CRLF injection or malformed addresses
	// never reach SMTP.
	validated := make([]confirmedRecipient, 0, len(recipients))
	seenRecipients := make(map[ledgerKey]bool, len(recipients))
	for i, rec := range recipients {
		rawEmail := rec.recipientEmail()
		cleanEmail, err := validateRecipientEmail(rawEmail)
		if err != nil {
			return fmt.Errorf("recipient #%d (namespace=%q, email=%s): %w", i+1, sanitizeLogValue(rec.Namespace), maskEmail(rawEmail), err)
		}
		norm := confirmedRecipient{
			Namespace: strings.TrimSpace(rec.Namespace),
			Provider:  strings.TrimSpace(rec.Provider),
			Subject:   strings.TrimSpace(rec.Subject),
			Name:      sanitizeDisplayName(rec.Name),
			Email:     cleanEmail,
		}
		k := makeLedgerKey(norm.Namespace, norm.Email)
		if seenRecipients[k] {
			continue
		}
		seenRecipients[k] = true
		validated = append(validated, norm)
	}

	sentKeys, err := loadSentLedger(ledger, camp)
	if err != nil {
		return fmt.Errorf("read ledger %s: %w", ledger, err)
	}

	if !isSend {
		alreadySent := 0
		pending := 0
		for _, rec := range validated {
			if sentKeys[makeLedgerKey(rec.Namespace, rec.Email)] {
				alreadySent++
			} else {
				pending++
			}
		}
		fmt.Fprintf(r.out, "campaign=%s mode=dry-run confirmed=%d already_sent=%d pending=%d ledger=%s\n",
			camp, len(validated), alreadySent, pending, ledger)
		for _, rec := range validated {
			state := "pending"
			if sentKeys[makeLedgerKey(rec.Namespace, rec.Email)] {
				state = "already-sent"
			}
			fmt.Fprintf(r.out, "  [dry-run] namespace=%s to=%s status=%s\n",
				sanitizeLogValue(rec.Namespace), maskEmail(rec.Email), state)
		}
		fmt.Fprintf(r.out, "dry-run only: no emails sent; re-run with --send to deliver %d message(s)\n", pending)
		return nil
	}

	sentCount := 0
	skippedCount := 0
	failedCount := 0
	attempted := 0

	for _, rec := range validated {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		k := makeLedgerKey(rec.Namespace, rec.Email)
		if sentKeys[k] {
			skippedCount++
			fmt.Fprintf(r.out, "  [skip] namespace=%s to=%s (already sent)\n",
				sanitizeLogValue(rec.Namespace), maskEmail(rec.Email))
			continue
		}

		if attempted > 0 && r.pace > 0 {
			select {
			case <-time.After(r.pace):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		attempted++

		content, err := buildCampaignMailContent(subj, customBody, rec.Name)
		if err != nil {
			return fmt.Errorf("render email for namespace=%s: %w", sanitizeLogValue(rec.Namespace), err)
		}

		sendErr := sender.Send(rec.Email, content)
		if sendErr != nil {
			failedCount++
			safeErr := redactMailError(sendErr, rec.Email, smtpPassword, os.Getenv(secretEnv))
			_ = appendLedgerEntry(ledger, mailLedgerEntry{
				Campaign:  camp,
				Namespace: rec.Namespace,
				Email:     rec.Email,
				Status:    "failed",
				SentAt:    r.now(),
				Error:     safeErr,
			})
			fmt.Fprintf(r.out, "  [fail] namespace=%s to=%s err=%s\n",
				sanitizeLogValue(rec.Namespace), maskEmail(rec.Email), safeErr)
			continue
		}

		if err := appendLedgerEntry(ledger, mailLedgerEntry{
			Campaign:  camp,
			Namespace: rec.Namespace,
			Email:     rec.Email,
			Status:    "sent",
			SentAt:    r.now(),
		}); err != nil {
			return fmt.Errorf("persist sent-ledger for namespace=%s to=%s: %w",
				sanitizeLogValue(rec.Namespace), maskEmail(rec.Email), err)
		}
		sentKeys[k] = true
		sentCount++
		fmt.Fprintf(r.out, "  [sent] namespace=%s to=%s\n",
			sanitizeLogValue(rec.Namespace), maskEmail(rec.Email))
	}

	fmt.Fprintf(r.out, "campaign=%s mode=send sent=%d skipped=%d failed=%d ledger=%s\n",
		camp, sentCount, skippedCount, failedCount, ledger)
	if failedCount > 0 {
		return fmt.Errorf("campaign %s completed with %d delivery failure(s) (sent=%d, skipped=%d)", camp, failedCount, sentCount, skippedCount)
	}
	return nil
}

func makeLedgerKey(namespace, email string) ledgerKey {
	return ledgerKey{
		Namespace: strings.TrimSpace(namespace),
		Email:     strings.ToLower(strings.TrimSpace(email)),
	}
}

func loadSentLedger(path, campaign string) (map[ledgerKey]bool, error) {
	ledgerInProcMu.Lock()
	defer ledgerInProcMu.Unlock()

	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return make(map[ledgerKey]bool), nil
		}
		return nil, err
	}
	defer f.Close()

	sent := make(map[ledgerKey]bool)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 16*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var entry mailLedgerEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			return nil, fmt.Errorf("corrupt ledger line: %w", err)
		}
		if entry.Status == "sent" && (entry.Campaign == "" || entry.Campaign == campaign) {
			sent[makeLedgerKey(entry.Namespace, entry.Email)] = true
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return sent, nil
}

func appendLedgerEntry(path string, entry mailLedgerEntry) error {
	ledgerInProcMu.Lock()
	defer ledgerInProcMu.Unlock()

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	releaseLock, err := acquirePortableLock(path + ".lock")
	if err != nil {
		return err
	}
	defer releaseLock()

	raw, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')

	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Chmod(0o600); err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		return err
	}
	return f.Sync()
}

func acquirePortableLock(lockPath string) (func(), error) {
	deadline := time.Now().Add(5 * time.Second)
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = f.Close()
			return func() {
				_ = os.Remove(lockPath)
			}, nil
		}
		if !os.IsExist(err) {
			return nil, err
		}
		if info, statErr := os.Stat(lockPath); statErr == nil && time.Since(info.ModTime()) > 2*time.Minute {
			_ = os.Remove(lockPath)
			continue
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timed out waiting for ledger lock %s", lockPath)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func validateHeaderText(s, field string) error {
	if strings.TrimSpace(s) == "" {
		return fmt.Errorf("%s cannot be empty", field)
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return fmt.Errorf("%s contains invalid control character", field)
		}
	}
	return nil
}

func validateRecipientEmail(raw string) (string, error) {
	for _, r := range raw {
		if unicode.IsControl(r) {
			return "", fmt.Errorf("recipient email contains invalid control character")
		}
	}
	clean, err := contact.ValidateAddress(raw)
	if err != nil {
		return "", fmt.Errorf("invalid recipient email: %w", err)
	}
	return clean, nil
}

func validateSMTPConfig(addr, mailFrom string) error {
	for _, r := range addr {
		if unicode.IsControl(r) {
			return fmt.Errorf("WANCTL_SMTP_ADDR contains invalid control character")
		}
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || strings.TrimSpace(host) == "" || strings.TrimSpace(port) == "" {
		return fmt.Errorf("invalid WANCTL_SMTP_ADDR (want host:port)")
	}
	for _, r := range mailFrom {
		if unicode.IsControl(r) {
			return fmt.Errorf("WANCTL_MAIL_FROM contains invalid control character")
		}
	}
	parsed, err := mail.ParseAddress(mailFrom)
	if err != nil || parsed.Address == "" || !strings.Contains(parsed.Address, "@") {
		return fmt.Errorf("invalid WANCTL_MAIL_FROM")
	}
	return nil
}

func sanitizeDisplayName(name string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(name) {
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func sanitizeLogValue(s string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(s) {
		if unicode.IsControl(r) {
			b.WriteByte('?')
			continue
		}
		b.WriteRune(r)
	}
	if b.Len() == 0 {
		return "-"
	}
	return b.String()
}

// maskEmail masks an address as "a***@domain.com" so full addresses never appear
// in CI/log/error output.
func maskEmail(raw string) string {
	var clean strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		if !unicode.IsControl(r) {
			clean.WriteRune(r)
		}
	}
	s := clean.String()
	at := strings.LastIndex(s, "@")
	if at < 0 || at == len(s)-1 {
		return "***"
	}
	local := s[:at]
	domain := s[at+1:]
	if local == "" {
		return "***@" + domain
	}
	first, _ := utf8.DecodeRuneInString(local)
	if first == utf8.RuneError {
		return "***@" + domain
	}
	return string(first) + "***@" + domain
}

var defaultPrivacyHTMLTmpl = template.Must(template.New("privacy-notice").Parse(`<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="color-scheme" content="light">
<meta name="supported-color-schemes" content="light">
<title>{{.Subject}}</title>
</head>
<body style="margin:0;padding:0;background:#ffffff;">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0" style="background:#ffffff;">
<tr>
<td align="center" style="padding:40px 24px 48px;">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0" style="max-width:520px;font-family:'Schibsted Grotesk','Helvetica Neue',Helvetica,Arial,'PingFang SC','Hiragino Sans GB','Microsoft YaHei',sans-serif;color:#1d1d1f;text-align:left;">
<tr>
<td style="padding:0 0 32px;font-size:17px;line-height:24px;font-weight:600;letter-spacing:-0.4px;color:#1d1d1f;">wanctl</td>
</tr>
<tr>
<td style="font-size:24px;line-height:30px;font-weight:600;letter-spacing:-0.4px;color:#1d1d1f;">遥测与隐私说明</td>
</tr>
<tr>
<td lang="en" style="padding:4px 0 20px;font-size:15px;line-height:22px;color:#6e6e73;">Telemetry &amp; Privacy Notice (wanctl v0.32)</td>
</tr>
{{if .Name}}<tr>
<td style="padding:0 0 16px;font-size:15px;line-height:24px;color:#1d1d1f;">你好 {{.Name}} / Hi {{.Name}},</td>
</tr>
{{end}}<tr>
<td style="padding:0 0 14px;font-size:15px;line-height:24px;color:#1d1d1f;"><b>1. 本地记录仅包含纯性能与连接元信息</b><br>本地 <span style="font-family:SFMono-Regular,Menlo,Consolas,monospace;">metrics.jsonl</span>（用于 <span style="font-family:SFMono-Regular,Menlo,Consolas,monospace;">wanctl stats</span> / <span style="font-family:SFMono-Regular,Menlo,Consolas,monospace;">wanctl doctor</span>）仅记录耗时、字节数、传输路径、重试/对冲计数、允许列表错误码等连接性能指标，<b>严格绝不收集</b>命令内容、标准输出/错误、文件路径/文件名、环境变量、密钥/Token 或任何 IP 地址。<br><span lang="en" style="color:#6e6e73;">Local <span style="font-family:SFMono-Regular,Menlo,Consolas,monospace;">metrics.jsonl</span> records pure performance and connection meta-info only, and strictly NEVER collects commands, stdout/stderr, file paths, secrets/tokens, or IP addresses.</span></td>
</tr>
<tr>
<td style="padding:0 0 14px;font-size:15px;line-height:24px;color:#1d1d1f;"><b>2. 云端上传默认关闭（OFF）</b><br>向你自己的中继服务器上传遥测数据默认处于 <b>OFF</b> 状态（零字节、零请求；绝不发送给任何第三方）。<br><span lang="en" style="color:#6e6e73;">Cloud upload to your own relay defaults to <b>OFF</b> (zero bytes and zero requests until opted in; never sent to any third party).</span></td>
</tr>
<tr>
<td style="padding:0 0 24px;font-size:15px;line-height:24px;color:#1d1d1f;"><b>3. 如何随时开启或关闭</b><br>在命令行执行 <span style="font-family:SFMono-Regular,Menlo,Consolas,monospace;">wanctl config set telemetry=on</span> 或 <span style="font-family:SFMono-Regular,Menlo,Consolas,monospace;">wanctl config set telemetry=off</span>，或前往 Web Portal 设置页（Settings · Telemetry &amp; Diagnostics / 遥测与诊断）切换。<br><span lang="en" style="color:#6e6e73;">Toggle anytime via <span style="font-family:SFMono-Regular,Menlo,Consolas,monospace;">wanctl config set telemetry=on|off</span> or in Web Portal Settings.</span></td>
</tr>
<tr>
<td style="padding:16px 0 0;border-top:1px solid #d2d2d7;font-size:13px;line-height:20px;color:#6e6e73;">这是一封系统隐私告知邮件，仅发送至已确认的账号联系邮箱。</td>
</tr>
</table>
</td>
</tr>
</table>
</body>
</html>`))

var customBodyHTMLTmpl = template.Must(template.New("custom-mail").Parse(`<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="color-scheme" content="light">
<meta name="supported-color-schemes" content="light">
<title>{{.Subject}}</title>
</head>
<body style="margin:0;padding:0;background:#ffffff;">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0" style="background:#ffffff;">
<tr>
<td align="center" style="padding:40px 24px 48px;">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0" style="max-width:520px;font-family:'Schibsted Grotesk','Helvetica Neue',Helvetica,Arial,'PingFang SC','Hiragino Sans GB','Microsoft YaHei',sans-serif;color:#1d1d1f;text-align:left;">
<tr>
<td style="padding:0 0 24px;font-size:17px;line-height:24px;font-weight:600;letter-spacing:-0.4px;color:#1d1d1f;">wanctl</td>
</tr>
<tr>
<td style="font-size:15px;line-height:24px;color:#1d1d1f;white-space:pre-wrap;">{{.Body}}</td>
</tr>
</table>
</td>
</tr>
</table>
</body>
</html>`))

func buildCampaignMailContent(subject, customBody, recipientName string) (notifyMailContent, error) {
	if customBody != "" {
		var htmlBuf bytes.Buffer
		if err := customBodyHTMLTmpl.Execute(&htmlBuf, struct {
			Subject string
			Body    string
		}{Subject: subject, Body: customBody}); err != nil {
			return notifyMailContent{}, err
		}
		return notifyMailContent{
			Subject: subject,
			Text:    customBody + "\n",
			HTML:    htmlBuf.String(),
		}, nil
	}

	var htmlBuf bytes.Buffer
	if err := defaultPrivacyHTMLTmpl.Execute(&htmlBuf, struct {
		Subject string
		Name    string
	}{Subject: subject, Name: recipientName}); err != nil {
		return notifyMailContent{}, err
	}

	greeting := ""
	if recipientName != "" {
		greeting = fmt.Sprintf("你好 %s / Hi %s,\n\n", recipientName, recipientName)
	}
	text := greeting +
		"wanctl v0.32 遥测与隐私说明 · Telemetry & Privacy Notice\n\n" +
		"1. 本地记录仅包含纯性能与连接元信息\n" +
		"   本地 metrics.jsonl（用于 wanctl stats / wanctl doctor）仅记录耗时、字节数、传输路径、重试/对冲计数、允许列表错误码等连接性能指标，严格绝不收集命令内容、stdout/stderr、文件路径/文件名、环境变量、密钥/Token 或 IP 地址。\n" +
		"   Local metrics.jsonl records pure performance/connection meta-info only and strictly NEVER collects commands, stdout/stderr, paths, secrets, or IPs.\n\n" +
		"2. 云端上传默认关闭（OFF）\n" +
		"   向你自己的中继服务器上传遥测数据默认处于 OFF（零字节、零请求；绝不发送给任何第三方）。\n" +
		"   Cloud upload to your own relay defaults to OFF (zero bytes/requests until opted in).\n\n" +
		"3. 如何随时开启或关闭\n" +
		"   命令行执行 `wanctl config set telemetry=on` 或 `wanctl config set telemetry=off`，也可在 Web Portal 设置页（Settings · Telemetry & Diagnostics / 遥测与诊断）随时切换。\n" +
		"   Toggle anytime via `wanctl config set telemetry=on|off` or Web Portal Settings.\n"

	return notifyMailContent{
		Subject: subject,
		Text:    text,
		HTML:    htmlBuf.String(),
	}, nil
}

func buildNotifyMailMessage(from, to *mail.Address, m notifyMailContent) ([]byte, error) {
	if err := validateHeaderText(m.Subject, "subject"); err != nil {
		return nil, err
	}
	if strings.ContainsAny(from.Address, "\r\n") || strings.ContainsAny(from.Name, "\r\n") {
		return nil, fmt.Errorf("invalid mail sender")
	}
	if strings.ContainsAny(to.Address, "\r\n") || strings.ContainsAny(to.Name, "\r\n") {
		return nil, fmt.Errorf("invalid mail recipient")
	}

	var body bytes.Buffer
	parts := multipart.NewWriter(&body)
	for _, part := range []struct{ contentType, content string }{
		{"text/plain; charset=UTF-8", m.Text},
		{"text/html; charset=UTF-8", m.HTML},
	} {
		w, err := parts.CreatePart(textproto.MIMEHeader{
			"Content-Type":              {part.contentType},
			"Content-Transfer-Encoding": {"quoted-printable"},
		})
		if err != nil {
			return nil, err
		}
		enc := quotedprintable.NewWriter(w)
		if _, err := enc.Write([]byte(part.content)); err != nil {
			return nil, err
		}
		if err := enc.Close(); err != nil {
			return nil, err
		}
	}
	if err := parts.Close(); err != nil {
		return nil, err
	}

	domain := "localhost"
	if at := strings.LastIndex(from.Address, "@"); at >= 0 && at+1 < len(from.Address) {
		domain = from.Address[at+1:]
	}

	var out bytes.Buffer
	fmt.Fprintf(&out, "From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMessage-ID: <%s@%s>\r\nMIME-Version: 1.0\r\nContent-Type: %s\r\n\r\n",
		from.String(), to.String(), mime.QEncoding.Encode("UTF-8", m.Subject), time.Now().UTC().Format(time.RFC1123Z),
		rand.Text(), domain,
		mime.FormatMediaType("multipart/alternative", map[string]string{"boundary": parts.Boundary()}))
	out.Write(body.Bytes())
	return out.Bytes(), nil
}

func (s *notifySMTPSender) Send(to string, m notifyMailContent) error {
	if err := validateHeaderText(m.Subject, "subject"); err != nil {
		return err
	}
	cleanTo, err := validateRecipientEmail(to)
	if err != nil {
		return err
	}
	if err := validateSMTPConfig(s.addr, s.from); err != nil {
		return err
	}
	from, err := mail.ParseAddress(s.from)
	if err != nil {
		return fmt.Errorf("invalid mail sender")
	}
	recipient := &mail.Address{Address: cleanTo}

	host, port, err := net.SplitHostPort(s.addr)
	if err != nil {
		return fmt.Errorf("invalid SMTP address")
	}

	ctx, cancel := context.WithTimeout(context.Background(), notifyMailSendTimeout)
	defer cancel()

	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", s.addr)
	if err != nil {
		return err
	}
	defer conn.Close()

	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return err
		}
	}

	tlsCfg := s.tlsConfig
	if tlsCfg == nil {
		tlsCfg = &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	}
	return s.sendConn(conn, host, port, tlsCfg, from, recipient, m)
}

func (s *notifySMTPSender) sendConn(conn net.Conn, host, port string, tlsCfg *tls.Config, from, to *mail.Address, m notifyMailContent) error {
	msgBytes, err := buildNotifyMailMessage(from, to, m)
	if err != nil {
		return err
	}
	if port == "465" {
		conn = tls.Client(conn, tlsCfg)
	}
	client, err := smtp.NewClient(conn, host)
	if err != nil {
		return notifySMTPStep("greeting", err)
	}
	defer client.Close()

	if port != "465" {
		if ok, _ := client.Extension("STARTTLS"); !ok {
			return fmt.Errorf("SMTP server does not offer STARTTLS")
		}
		if err := client.StartTLS(tlsCfg); err != nil {
			return notifySMTPStep("starttls", err)
		}
	}
	if s.user != "" || s.password != "" {
		if err := client.Auth(smtp.PlainAuth("", s.user, s.password, host)); err != nil {
			return notifySMTPStep("auth", err)
		}
	}
	if err := client.Mail(from.Address); err != nil {
		return notifySMTPStep("mail from", err)
	}
	if err := client.Rcpt(to.Address); err != nil {
		return notifySMTPStep("rcpt to", err)
	}
	writer, err := client.Data()
	if err != nil {
		return notifySMTPStep("data", err)
	}
	if _, err := writer.Write(msgBytes); err != nil {
		return notifySMTPStep("data", err)
	}
	if err := writer.Close(); err != nil {
		return notifySMTPStep("data", err)
	}
	_ = client.Quit()
	return nil
}

type notifySMTPStepError struct {
	step string
	err  error
}

func (e *notifySMTPStepError) Error() string { return "smtp " + e.step + ": " + e.err.Error() }
func (e *notifySMTPStepError) Unwrap() error { return e.err }

func notifySMTPStep(step string, err error) error {
	if err == nil {
		return nil
	}
	return &notifySMTPStepError{step, err}
}

func redactSecretErr(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	for _, s := range secrets {
		if s != "" {
			msg = strings.ReplaceAll(msg, s, "[redacted]")
		}
	}
	return errors.New(msg)
}

func redactMailError(err error, recipient string, secrets ...string) string {
	prefix := ""
	var step *notifySMTPStepError
	if errors.As(err, &step) {
		prefix = "smtp " + step.step + ": "
	}
	var reply *textproto.Error
	if errors.As(err, &reply) {
		return fmt.Sprintf("%sSMTP status %d", prefix, reply.Code)
	}
	msg := err.Error()
	if recipient != "" {
		masked := maskEmail(recipient)
		msg = replaceCaseInsensitive(msg, recipient, masked)
	}
	for _, s := range secrets {
		if s != "" {
			msg = strings.ReplaceAll(msg, s, "[redacted]")
		}
	}
	return msg
}

func replaceCaseInsensitive(s, oldVal, newVal string) string {
	if oldVal == "" {
		return s
	}
	lowerS := strings.ToLower(s)
	lowerOld := strings.ToLower(oldVal)
	var b strings.Builder
	i := 0
	for {
		idx := strings.Index(lowerS[i:], lowerOld)
		if idx < 0 {
			b.WriteString(s[i:])
			break
		}
		b.WriteString(s[i : i+idx])
		b.WriteString(newVal)
		i += idx + len(oldVal)
	}
	return b.String()
}
