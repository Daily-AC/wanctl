//go:build !slimagent

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/textproto"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func testSMTPTLS(t *testing.T, host string) (clientTLS, serverTLS *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	clientCfg := &tls.Config{
		ServerName: host,
		RootCAs:    roots,
		MinVersion: tls.VersionTLS12,
	}
	serverCfg := &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		MinVersion:   tls.VersionTLS12,
	}
	return clientCfg, serverCfg
}

type capturedMail struct {
	From string
	To   string
	Data string
}

type mockSMTPServer struct {
	addr      string
	clientTLS *tls.Config
	mu        sync.Mutex
	received  []capturedMail
	failRcpt  map[string]string // lower(email) -> "550 ..."
	ln        net.Listener
	wg        sync.WaitGroup
}

func startMockSTARTTLSServer(t *testing.T, wantUser, wantPass string) *mockSMTPServer {
	t.Helper()
	clientTLS, serverTLS := testSMTPTLS(t, "127.0.0.1")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &mockSMTPServer{
		addr:      ln.Addr().String(),
		clientTLS: clientTLS,
		failRcpt:  make(map[string]string),
		ln:        ln,
	}
	srv.wg.Add(1)
	go func() {
		defer srv.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			srv.wg.Add(1)
			go func(c net.Conn) {
				defer srv.wg.Done()
				srv.handleConn(c, serverTLS, wantUser, wantPass)
			}(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		srv.wg.Wait()
	})
	return srv
}

func (s *mockSMTPServer) handleConn(conn net.Conn, serverTLS *tls.Config, wantUser, wantPass string) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	rw := textproto.NewConn(conn)
	if err := rw.PrintfLine("220 mock.smtp ready"); err != nil {
		return
	}
	tlsUpgraded := false
	authed := false
	var mailFrom, rcptTo string

	for {
		line, err := rw.ReadLine()
		if err != nil {
			return
		}
		upper := strings.ToUpper(line)
		switch {
		case strings.HasPrefix(upper, "EHLO "):
			if !tlsUpgraded {
				_ = rw.PrintfLine("250-mock.smtp\r\n250 STARTTLS")
			} else {
				_ = rw.PrintfLine("250-mock.smtp\r\n250 AUTH PLAIN")
			}
		case upper == "STARTTLS":
			_ = rw.PrintfLine("220 ready for TLS")
			tlsConn := tls.Server(conn, serverTLS)
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			conn = tlsConn
			rw = textproto.NewConn(conn)
			tlsUpgraded = true
		case strings.HasPrefix(upper, "AUTH PLAIN "):
			if !tlsUpgraded {
				_ = rw.PrintfLine("530 must issue STARTTLS first")
				return
			}
			want := base64.StdEncoding.EncodeToString([]byte("\x00" + wantUser + "\x00" + wantPass))
			if strings.TrimSpace(line[len("AUTH PLAIN "):]) != want {
				_ = rw.PrintfLine("535 invalid credentials")
				return
			}
			authed = true
			_ = rw.PrintfLine("235 authenticated")
		case strings.HasPrefix(upper, "MAIL FROM:"):
			if !tlsUpgraded || !authed {
				_ = rw.PrintfLine("530 auth required")
				return
			}
			mailFrom = strings.TrimSpace(line[len("MAIL FROM:"):])
			_ = rw.PrintfLine("250 sender ok")
		case strings.HasPrefix(upper, "RCPT TO:"):
			addr := strings.Trim(strings.TrimSpace(line[len("RCPT TO:"):]), "<>")
			s.mu.Lock()
			failMsg := s.failRcpt[strings.ToLower(addr)]
			s.mu.Unlock()
			if failMsg != "" {
				_ = rw.PrintfLine("%s", failMsg)
				continue
			}
			rcptTo = addr
			_ = rw.PrintfLine("250 recipient ok")
		case upper == "DATA":
			_ = rw.PrintfLine("354 send message")
			data, err := rw.ReadDotBytes()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.received = append(s.received, capturedMail{
				From: mailFrom,
				To:   rcptTo,
				Data: string(data),
			})
			s.mu.Unlock()
			_ = rw.PrintfLine("250 queued")
		case upper == "QUIT":
			_ = rw.PrintfLine("221 bye")
			return
		default:
			_ = rw.PrintfLine("502 unimplemented")
		}
	}
}

func startMockConfirmedRelay(t *testing.T, wantSecret string, handler func() ([]byte, int)) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/admin/contact-emails/confirmed" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("X-Admin-Secret") != wantSecret {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		body, status := handler()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
}

func TestAdminNotifyEmailDryRunDefault(t *testing.T) {
	cfgDir := filepath.Join(t.TempDir(), "cfg")
	t.Setenv("WANCTL_CONFIG_DIR", cfgDir)
	t.Setenv("WANCTL_ADMIN_SECRET", "supersecret-admin-token-0123456789")
	t.Setenv("WANCTL_SMTP_ADDR", "")
	t.Setenv("WANCTL_SMTP_USER", "")
	t.Setenv("WANCTL_SMTP_PASSWORD", "")
	t.Setenv("WANCTL_MAIL_FROM", "")

	relay := startMockConfirmedRelay(t, "supersecret-admin-token-0123456789", func() ([]byte, int) {
		// Mix "email" and "address" fields to prove compatibility with both shapes.
		return []byte(`{"recipients":[
			{"namespace":"alice","email":"alice@example.com","name":"Alice"},
			{"namespace":"bob","address":"bob@example.org","name":"Bob"}
		]}`), http.StatusOK
	})
	defer relay.Close()
	t.Setenv("WANCTL_RELAY", relay.URL)

	var out bytes.Buffer
	runner := defaultNotifyEmailRunner(&out)
	senderCalled := false
	runner.newSender = func(addr, user, password, from string) notifyMailSender {
		senderCalled = true
		return nil
	}

	if err := runner.run(context.Background(), []string{"--campaign", "telemetry-v0.32"}); err != nil {
		t.Fatalf("dry-run failed: %v\n%s", err, out.String())
	}
	if senderCalled {
		t.Fatalf("SMTP sender must not be constructed/called in default dry-run mode")
	}

	ledgerPath := filepath.Join(cfgDir, "email-campaign-telemetry-v0.32.jsonl")
	if _, err := os.Stat(ledgerPath); !os.IsNotExist(err) {
		t.Fatalf("dry-run should not create ledger file, stat err = %v", err)
	}

	got := out.String()
	for _, want := range []string{"mode=dry-run", "confirmed=2", "already_sent=0", "pending=2", "a***@example.com", "b***@example.org"} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
	for _, leak := range []string{"alice@example.com", "bob@example.org", "supersecret-admin-token"} {
		if strings.Contains(got, leak) {
			t.Errorf("output leaked %q:\n%s", leak, got)
		}
	}

	// Conflicting flags must fail.
	if err := runner.run(context.Background(), []string{"--campaign", "telemetry-v0.32", "--dry-run", "--send"}); err == nil {
		t.Fatalf("expected error combining --dry-run and --send")
	}
	if err := runner.run(context.Background(), []string{"--campaign", "telemetry-v0.32", "--dry-run=false"}); err == nil {
		t.Fatalf("expected error for --dry-run=false without --send")
	}
}

func TestAdminNotifyEmailSendAndIdempotentLedger(t *testing.T) {
	cfgDir := filepath.Join(t.TempDir(), "cfg")
	t.Setenv("WANCTL_CONFIG_DIR", cfgDir)
	adminSecret := "admin-secret-value-0123456789abcdef"
	smtpPass := "smtp-secret-pass-987654321"
	t.Setenv("WANCTL_ADMIN_SECRET", adminSecret)

	smtpSrv := startMockSTARTTLSServer(t, "mailer", smtpPass)
	smtpSrv.failRcpt["bob@example.com"] = "550 Rejected <bob@example.com>"

	t.Setenv("WANCTL_SMTP_ADDR", smtpSrv.addr)
	t.Setenv("WANCTL_SMTP_USER", "mailer")
	t.Setenv("WANCTL_SMTP_PASSWORD", smtpPass)
	t.Setenv("WANCTL_MAIL_FROM", "wanctl <noreply@example.com>")

	relay := startMockConfirmedRelay(t, adminSecret, func() ([]byte, int) {
		// Include duplicate (alice, alice@example.com) to confirm intra-run dedup too.
		return []byte(`{"recipients":[
			{"namespace":"alice","address":"alice@example.com","name":"Alice"},
			{"namespace":"alice","address":"ALICE@EXAMPLE.COM","name":"Alice"},
			{"namespace":"bob","address":"bob@example.com","name":"Bob"},
			{"namespace":"carol","email":"carol@example.net","name":"Carol"}
		]}`), http.StatusOK
	})
	defer relay.Close()
	t.Setenv("WANCTL_RELAY", relay.URL)

	var out bytes.Buffer
	runner := defaultNotifyEmailRunner(&out)
	runner.pace = 10 * time.Millisecond
	runner.newSender = func(addr, user, password, from string) notifyMailSender {
		return &notifySMTPSender{
			addr:      addr,
			user:      user,
			password:  password,
			from:      from,
			tlsConfig: smtpSrv.clientTLS,
		}
	}

	// First run: bob fails with 550, alice (once) and carol succeed.
	err := runner.run(context.Background(), []string{"--campaign", "telemetry-v0.32", "--send"})
	if err == nil {
		t.Fatalf("expected error due to bob failure")
	}
	for _, leak := range []string{"alice@example.com", "bob@example.com", "carol@example.net", smtpPass, adminSecret, "Rejected"} {
		if strings.Contains(strings.ToLower(err.Error()), strings.ToLower(leak)) {
			t.Errorf("error leaked %q: %v", leak, err)
		}
		if strings.Contains(strings.ToLower(out.String()), strings.ToLower(leak)) {
			t.Errorf("output leaked %q:\n%s", leak, out.String())
		}
	}

	smtpSrv.mu.Lock()
	firstRunCount := len(smtpSrv.received)
	smtpSrv.mu.Unlock()
	if firstRunCount != 2 {
		t.Fatalf("first run delivered %d messages, want 2 (alice once + carol)", firstRunCount)
	}

	ledgerPath := filepath.Join(cfgDir, "email-campaign-telemetry-v0.32.jsonl")
	info, statErr := os.Stat(ledgerPath)
	if statErr != nil {
		t.Fatalf("stat ledger: %v", statErr)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("ledger mode = %o, want 0600", info.Mode().Perm())
	}

	// Fix bob on SMTP and re-run: alice & carol MUST be skipped; only bob delivered!
	smtpSrv.mu.Lock()
	delete(smtpSrv.failRcpt, "bob@example.com")
	smtpSrv.mu.Unlock()
	out.Reset()

	if err := runner.run(context.Background(), []string{"--campaign", "telemetry-v0.32", "--send"}); err != nil {
		t.Fatalf("second run failed: %v\n%s", err, out.String())
	}

	smtpSrv.mu.Lock()
	totalCount := len(smtpSrv.received)
	lastMsg := smtpSrv.received[totalCount-1]
	smtpSrv.mu.Unlock()
	if totalCount != 3 {
		t.Fatalf("total delivered after retry = %d, want 3 (no duplicates)", totalCount)
	}
	if !strings.EqualFold(lastMsg.To, "bob@example.com") {
		t.Fatalf("retried recipient = %q, want bob@example.com", lastMsg.To)
	}
	if !strings.Contains(out.String(), "sent=1 skipped=2 failed=0") {
		t.Errorf("unexpected second run summary:\n%s", out.String())
	}

	// Third run in default dry-run reports already_sent=3 pending=0.
	out.Reset()
	if err := runner.run(context.Background(), []string{"--campaign", "telemetry-v0.32"}); err != nil {
		t.Fatalf("post-send dry-run failed: %v", err)
	}
	if !strings.Contains(out.String(), "confirmed=3 already_sent=3 pending=0") {
		t.Errorf("expected confirmed=3 already_sent=3 pending=0 in dry-run:\n%s", out.String())
	}
}

func TestAdminNotifyEmailTLSModesAndRefusesPlaintext(t *testing.T) {
	for _, port := range []string{"465", "587"} {
		t.Run("port_"+port, func(t *testing.T) {
			clientTLS, serverTLS := testSMTPTLS(t, "smtp.example")
			clientConn, serverConn := net.Pipe()
			defer clientConn.Close()

			deadline := time.Now().Add(3 * time.Second)
			_ = clientConn.SetDeadline(deadline)
			_ = serverConn.SetDeadline(deadline)

			done := make(chan error, 1)
			var captured string
			go func() {
				defer serverConn.Close()
				conn := serverConn
				if port == "465" {
					conn = tls.Server(conn, serverTLS)
				}
				rw := textproto.NewConn(conn)
				reply := func(s string) error { return rw.PrintfLine("%s", s) }
				expect := func(prefix string) error {
					line, err := rw.ReadLine()
					if err != nil {
						return err
					}
					if !strings.HasPrefix(line, prefix) {
						return fmt.Errorf("got %q, want prefix %q", line, prefix)
					}
					return nil
				}
				run := func() error {
					if err := reply("220 smtp.example ready"); err != nil {
						return err
					}
					if err := expect("EHLO "); err != nil {
						return err
					}
					if port != "465" {
						if err := reply("250-smtp.example\r\n250 STARTTLS"); err != nil {
							return err
						}
						if err := expect("STARTTLS"); err != nil {
							return err
						}
						if err := reply("220 ready for TLS"); err != nil {
							return err
						}
						conn = tls.Server(serverConn, serverTLS)
						rw = textproto.NewConn(conn)
						if err := expect("EHLO "); err != nil {
							return err
						}
					}
					if err := reply("250-smtp.example\r\n250 AUTH PLAIN"); err != nil {
						return err
					}
					wantAuth := "AUTH PLAIN " + base64.StdEncoding.EncodeToString([]byte("\x00u\x00p"))
					if err := expect(wantAuth); err != nil {
						return err
					}
					if err := reply("235 ok"); err != nil {
						return err
					}
					if err := expect("MAIL FROM:<noreply@example.com>"); err != nil {
						return err
					}
					if err := reply("250 ok"); err != nil {
						return err
					}
					if err := expect("RCPT TO:<alice@example.com>"); err != nil {
						return err
					}
					if err := reply("250 ok"); err != nil {
						return err
					}
					if err := expect("DATA"); err != nil {
						return err
					}
					if err := reply("354 go"); err != nil {
						return err
					}
					data, err := rw.ReadDotBytes()
					if err != nil {
						return err
					}
					captured = string(data)
					if err := reply("250 queued"); err != nil {
						return err
					}
					if err := expect("QUIT"); err != nil {
						return err
					}
					_ = reply("221 bye")
					_, err = io.Copy(io.Discard, conn)
					return err
				}
				done <- run()
			}()

			content, err := buildCampaignMailContent(defaultNotifyMailSubject, "", "Alice")
			if err != nil {
				t.Fatal(err)
			}
			sender := &notifySMTPSender{user: "u", password: "p"}
			err = sender.sendConn(clientConn, "smtp.example", port, clientTLS,
				&mail.Address{Address: "noreply@example.com"},
				&mail.Address{Address: "alice@example.com"},
				content)
			if err != nil {
				t.Fatalf("sendConn(%s): %v", port, err)
			}
			if err := <-done; err != nil {
				t.Fatalf("server(%s): %v", port, err)
			}

			msg, err := mail.ReadMessage(strings.NewReader(captured))
			if err != nil {
				t.Fatalf("parse sent RFC5322 message: %v", err)
			}
			subj, err := (&mime.WordDecoder{}).DecodeHeader(msg.Header.Get("Subject"))
			if err != nil || subj != defaultPrivacySubjectOr(defaultNotifyMailSubject) {
				t.Errorf("decoded subject = %q, %v", subj, err)
			}
			mediaType, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
			if err != nil || mediaType != "multipart/alternative" {
				t.Fatalf("content-type = %q, %v", msg.Header.Get("Content-Type"), err)
			}
			mr := multipart.NewReader(msg.Body, params["boundary"])
			var decodedParts []string
			for {
				part, err := mr.NextRawPart()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				b, err := io.ReadAll(quotedprintable.NewReader(part))
				if err != nil {
					t.Fatal(err)
				}
				decodedParts = append(decodedParts, string(b))
			}
			if len(decodedParts) != 2 {
				t.Fatalf("expected 2 MIME parts, got %d", len(decodedParts))
			}
			for _, partText := range decodedParts {
				for _, mustContain := range []string{
					"metrics.jsonl",
					"OFF",
					"wanctl config set telemetry=on",
					"wanctl config set telemetry=off",
					"Web Portal",
				} {
					if !strings.Contains(partText, mustContain) {
						t.Errorf("MIME part missing %q:\n%s", mustContain, partText)
					}
				}
			}
		})
	}

	t.Run("refuses_plaintext_without_starttls", func(t *testing.T) {
		clientConn, serverConn := net.Pipe()
		defer clientConn.Close()
		deadline := time.Now().Add(time.Second)
		_ = clientConn.SetDeadline(deadline)
		_ = serverConn.SetDeadline(deadline)

		seen := make(chan string, 1)
		go func() {
			defer serverConn.Close()
			fmt.Fprint(serverConn, "220 ready\r\n")
			br := bufio.NewReader(serverConn)
			_, _ = br.ReadString('\n')
			fmt.Fprint(serverConn, "250-smtp.example\r\n250 AUTH PLAIN\r\n")
			rest, _ := io.ReadAll(br)
			seen <- string(rest)
		}()
		sender := &notifySMTPSender{user: "u", password: "p"}
		err := sender.sendConn(clientConn, "smtp.example", "587",
			&tls.Config{ServerName: "smtp.example", MinVersion: tls.VersionTLS12},
			&mail.Address{Address: "noreply@example.com"},
			&mail.Address{Address: "alice@example.com"},
			notifyMailContent{Subject: "test", Text: "hi", HTML: "<p>hi</p>"})
		if err == nil || !strings.Contains(err.Error(), "STARTTLS") {
			t.Fatalf("expected STARTTLS refusal, got %v", err)
		}
		if rest := <-seen; strings.Contains(rest, "AUTH") || strings.Contains(rest, "MAIL") {
			t.Fatalf("credentials or mail sent over plaintext: %q", rest)
		}
	})
}

func defaultPrivacySubjectOr(s string) string { return s }

func TestAdminNotifyEmailCRLFInjectionRejected(t *testing.T) {
	cfgDir := filepath.Join(t.TempDir(), "cfg")
	t.Setenv("WANCTL_CONFIG_DIR", cfgDir)
	t.Setenv("WANCTL_ADMIN_SECRET", "admin-secret-0123456789abcdef012345")
	t.Setenv("WANCTL_SMTP_ADDR", "127.0.0.1:587")
	t.Setenv("WANCTL_SMTP_USER", "u")
	t.Setenv("WANCTL_SMTP_PASSWORD", "p")
	t.Setenv("WANCTL_MAIL_FROM", "noreply@example.com")

	// Direct sender rejection for subject and recipient CRLF.
	sender := &notifySMTPSender{
		addr:     "127.0.0.1:587",
		user:     "u",
		password: "p",
		from:     "noreply@example.com",
	}
	if err := sender.Send("alice@example.com\r\nBcc: evil@attacker.com", notifyMailContent{Subject: "ok", Text: "x", HTML: "<p>x</p>"}); err == nil {
		t.Fatalf("expected CRLF recipient rejection")
	}
	if err := sender.Send("alice@example.com", notifyMailContent{Subject: "hello\r\nBcc: evil@attacker.com", Text: "x", HTML: "<p>x</p>"}); err == nil {
		t.Fatalf("expected CRLF subject rejection")
	}

	// Runner rejects CRLF subject before contacting relay/SMTP.
	var out bytes.Buffer
	runner := defaultNotifyEmailRunner(&out)
	runner.fetchContacts = func(string) ([]confirmedRecipient, error) {
		t.Fatalf("relay should not be queried when --subject has CRLF")
		return nil, nil
	}
	if err := runner.run(context.Background(), []string{"--campaign", "camp1", "--subject", "Hi\r\nBcc: evil@attacker.com"}); err == nil {
		t.Fatalf("expected runner to reject CRLF in --subject")
	}

	// Runner rejects CRLF in WANCTL_MAIL_FROM before sending.
	t.Setenv("WANCTL_MAIL_FROM", "noreply@example.com\r\nBcc: evil@attacker.com")
	if err := runner.run(context.Background(), []string{"--campaign", "camp1", "--send"}); err == nil {
		t.Fatalf("expected runner to reject CRLF in WANCTL_MAIL_FROM")
	}
	t.Setenv("WANCTL_MAIL_FROM", "noreply@example.com")

	// Runner rejects CRLF-poisoned recipient returned from relay without calling SMTP.
	for _, badAddr := range []string{
		"alice@example.com\r\nBcc: evil@attacker.com",
		"alice@example.com\nX-Evil: 1",
		"123+octocat@users.noreply.github.com",
	} {
		out.Reset()
		relay := startMockConfirmedRelay(t, "admin-secret-0123456789abcdef012345", func() ([]byte, int) {
			b, _ := json.Marshal(map[string]any{
				"recipients": []map[string]string{
					{"namespace": "alice", "address": badAddr, "name": "Alice"},
				},
			})
			return b, http.StatusOK
		})
		t.Setenv("WANCTL_RELAY", relay.URL)

		sendCalls := 0
		r2 := defaultNotifyEmailRunner(&out)
		r2.newSender = func(addr, user, password, from string) notifyMailSender {
			return &stubMailSender{fn: func(string, notifyMailContent) error {
				sendCalls++
				return nil
			}}
		}
		err := r2.run(context.Background(), []string{"--campaign", "camp1", "--send"})
		relay.Close()
		if err == nil {
			t.Fatalf("expected rejection for bad recipient %q", badAddr)
		}
		if sendCalls != 0 {
			t.Fatalf("SMTP must not be called for invalid recipient %q", badAddr)
		}
		if strings.Contains(err.Error(), "evil@attacker.com") || strings.Contains(err.Error(), "alice@example.com") {
			t.Errorf("error leaked raw address: %v", err)
		}
	}
}

type stubMailSender struct {
	fn func(to string, m notifyMailContent) error
}

func (s *stubMailSender) Send(to string, m notifyMailContent) error {
	return s.fn(to, m)
}

func TestAdminNotifyEmailAddressMaskingAndRedaction(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"alice@example.com", "a***@example.com"},
		{"a@example.com", "a***@example.com"},
		{"bob.smith@corp.co.jp", "b***@corp.co.jp"},
		{"@example.com", "***@example.com"},
		{"not-an-email", "***"},
		{"bad\r\n@evil.com", "b***@evil.com"},
	}
	for _, tc := range cases {
		if got := maskEmail(tc.in); got != tc.want {
			t.Errorf("maskEmail(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	err1 := notifySMTPStep("rcpt to", &textproto.Error{Code: 550, Msg: "5.1.1 <Alice@Example.com> User unknown"})
	if got := redactMailError(err1, "alice@example.com", "s3cr3t"); got != "smtp rcpt to: SMTP status 550" {
		t.Errorf("redactMailError(textproto) = %q", got)
	}

	err2 := fmt.Errorf("failed delivering to ALICE@EXAMPLE.COM with password=s3cr3t admin=adm1n")
	got2 := redactMailError(err2, "alice@example.com", "s3cr3t", "adm1n")
	if strings.Contains(strings.ToLower(got2), "alice@example.com") ||
		strings.Contains(got2, "s3cr3t") ||
		strings.Contains(got2, "adm1n") ||
		!strings.Contains(got2, "a***@example.com") {
		t.Errorf("redactMailError did not properly mask/redact: %q", got2)
	}
}

func TestAdminNotifyEmailCustomBodyPaceAndCampaignValidation(t *testing.T) {
	cfgDir := filepath.Join(t.TempDir(), "cfg")
	t.Setenv("WANCTL_CONFIG_DIR", cfgDir)
	t.Setenv("CUSTOM_SECRET", "custom-secret-0123456789abcdef012345")
	t.Setenv("WANCTL_SMTP_ADDR", "127.0.0.1:587")
	t.Setenv("WANCTL_SMTP_USER", "u")
	t.Setenv("WANCTL_SMTP_PASSWORD", "p")
	t.Setenv("WANCTL_MAIL_FROM", "noreply@example.com")

	bodyFile := filepath.Join(t.TempDir(), "body.txt")
	if err := os.WriteFile(bodyFile, []byte("Line 1\n<script>alert(1)</script>\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	relay := startMockConfirmedRelay(t, "custom-secret-0123456789abcdef012345", func() ([]byte, int) {
		return []byte(`{"recipients":[
			{"namespace":"u1","address":"u1@example.com","name":"U1"},
			{"namespace":"u2","address":"u2@example.com","name":"U2"}
		]}`), http.StatusOK
	})
	defer relay.Close()
	t.Setenv("WANCTL_RELAY", relay.URL)

	var out bytes.Buffer
	var sent []notifyMailContent
	runner := defaultNotifyEmailRunner(&out)
	runner.pace = 30 * time.Millisecond
	runner.newSender = func(addr, user, password, from string) notifyMailSender {
		return &stubMailSender{fn: func(_ string, m notifyMailContent) error {
			sent = append(sent, m)
			return nil
		}}
	}

	start := time.Now()
	err := runner.run(context.Background(), []string{
		"--campaign", "notice-2026",
		"--subject", "Custom Notice",
		"--body-file", bodyFile,
		"--relay-secret-env", "CUSTOM_SECRET",
		"--send",
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("custom body send failed: %v", err)
	}
	if len(sent) != 2 {
		t.Fatalf("sent = %d, want 2", len(sent))
	}
	if elapsed < 25*time.Millisecond {
		t.Errorf("expected pacing delay between sends, elapsed = %v", elapsed)
	}
	if strings.Contains(sent[0].HTML, "<script>") || !strings.Contains(sent[0].HTML, "&lt;script&gt;") {
		t.Errorf("HTML body was not escaped:\n%s", sent[0].HTML)
	}

	// Path traversal / invalid campaign IDs must be rejected.
	for _, badCamp := range []string{"", "../evil", "bad/camp", "bad camp", ".hidden"} {
		if err := runner.run(context.Background(), []string{"--campaign", badCamp}); err == nil {
			t.Errorf("expected error for invalid campaign %q", badCamp)
		}
	}
}

func TestAdminSubcommandRouting(t *testing.T) {
	if err := cmdAdmin(nil); err == nil || !strings.Contains(err.Error(), "notify-email") {
		t.Errorf("expected usage mentioning notify-email, got %v", err)
	}
	if err := cmdAdmin([]string{"bogus"}); err == nil || !strings.Contains(err.Error(), "notify-email") {
		t.Errorf("expected unknown subcommand error mentioning notify-email, got %v", err)
	}
	if err := cmdAdmin([]string{"notify-email", "--campaign", "../bad"}); err == nil {
		t.Errorf("expected notify-email validation error through cmdAdmin")
	}
}

func TestAdminNotifyEmailLedgerKeyedByNamespaceEmailAndCampaign(t *testing.T) {
	cfgDir := filepath.Join(t.TempDir(), "cfg")
	t.Setenv("WANCTL_CONFIG_DIR", cfgDir)
	t.Setenv("WANCTL_ADMIN_SECRET", "admin-secret-0123456789abcdef012345")
	t.Setenv("WANCTL_SMTP_ADDR", "127.0.0.1:587")
	t.Setenv("WANCTL_SMTP_USER", "u")
	t.Setenv("WANCTL_SMTP_PASSWORD", "p")
	t.Setenv("WANCTL_MAIL_FROM", "noreply@example.com")

	relay := startMockConfirmedRelay(t, "admin-secret-0123456789abcdef012345", func() ([]byte, int) {
		return []byte(`{"recipients":[
			{"namespace":"ns1","email":"shared@example.com","name":"NS1"},
			{"namespace":"ns2","email":"shared@example.com","name":"NS2"}
		]}`), http.StatusOK
	})
	defer relay.Close()
	t.Setenv("WANCTL_RELAY", relay.URL)

	sharedLedger := filepath.Join(t.TempDir(), "shared.jsonl")
	var out bytes.Buffer
	var sentTo []string
	runner := defaultNotifyEmailRunner(&out)
	runner.pace = 0
	runner.newSender = func(addr, user, password, from string) notifyMailSender {
		return &stubMailSender{fn: func(to string, _ notifyMailContent) error {
			sentTo = append(sentTo, to)
			return nil
		}}
	}

	if err := runner.run(context.Background(), []string{"--campaign", "camp-a", "--ledger", sharedLedger, "--send"}); err != nil {
		t.Fatalf("camp-a failed: %v", err)
	}
	if len(sentTo) != 2 {
		t.Fatalf("expected 2 sends for distinct namespaces sharing email, got %d", len(sentTo))
	}

	// Re-run same campaign -> both skipped.
	sentTo = nil
	if err := runner.run(context.Background(), []string{"--campaign", "camp-a", "--ledger", sharedLedger, "--send"}); err != nil {
		t.Fatalf("camp-a retry failed: %v", err)
	}
	if len(sentTo) != 0 {
		t.Fatalf("expected 0 sends on camp-a re-run, got %d", len(sentTo))
	}

	// Different campaign sharing the same --ledger -> sends both again.
	if err := runner.run(context.Background(), []string{"--campaign", "camp-b", "--ledger", sharedLedger, "--send"}); err != nil {
		t.Fatalf("camp-b failed: %v", err)
	}
	if len(sentTo) != 2 {
		t.Fatalf("expected 2 sends for camp-b in shared ledger, got %d", len(sentTo))
	}
}
