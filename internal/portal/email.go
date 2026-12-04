package portal

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Contact-email confirmation gate (enabled when both GitHub OAuth and SMTP are configured).
// The relay owns addresses, tokens, and rate limits (internal/relay/contact.go).
const emailRequiredBody = "email-required"

func (s *Server) emailGate() bool { return s.oauthEnabled() && s.mailEnabled() }

func emailNext(next string) string {
	return "/auth/email?next=" + url.QueryEscape(safeNext(next))
}

type contactStatus struct {
	Address     string     `json:"address"`
	ConfirmedAt *time.Time `json:"confirmed_at"`
	Pending     string     `json:"pending"`
}

func (c contactStatus) confirmed() string {
	if c.ConfirmedAt == nil {
		return ""
	}
	return c.Address
}

func (s *Server) contactFor(p *principal) (contactStatus, error) {
	var out contactStatus
	err := adminDecodeGet(s.adminReq, "contact email", "/admin/contact-email",
		url.Values{"provider": {p.Provider}, "subject": {p.Subject}}, &out)
	return out, err
}

func (s *Server) atDoor(p *principal) bool {
	if !s.emailGate() {
		return false
	}
	c, err := s.contactFor(p)
	return err == nil && c.confirmed() == ""
}

func writeErrorJSON(w http.ResponseWriter, status int, token string, extra map[string]any) {
	body := map[string]any{"error": token}
	for k, v := range extra {
		body[k] = v
	}
	writeJSONStatus(w, status, body)
}

func relayErrorToken(status int, body []byte) string {
	token := strings.TrimSpace(string(body))
	if status >= 500 || token == "" {
		return "relay_error"
	}
	return token
}

func (s *Server) requireEmailGate(w http.ResponseWriter, r *http.Request) (*principal, bool) {
	if !s.emailGate() {
		http.NotFound(w, r)
		return nil, false
	}
	p := s.principalFrom(r)
	if p == nil {
		http.Error(w, "not signed in", http.StatusUnauthorized)
		return nil, false
	}
	if !s.contactAccountEnabled(w, p) {
		return nil, false
	}
	return p, true
}

func (s *Server) handleEmailPage(w http.ResponseWriter, r *http.Request) {
	if !s.emailGate() {
		http.NotFound(w, r)
		return
	}
	next := safeNext(r.URL.Query().Get("next"))
	p := s.principalFrom(r)
	if p == nil {
		http.Redirect(w, r, "/auth/login?next="+url.QueryEscape(emailNext(next)), http.StatusSeeOther)
		return
	}
	c, err := s.contactFor(p)
	if err != nil {
		http.Error(w, "relay unreachable", http.StatusBadGateway)
		return
	}
	if c.confirmed() != "" {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	state := "form"
	if c.Pending != "" {
		state = "sent"
	}
	s.render(w, "email.html", map[string]any{
		"Req": state, "Next": next, "Prefill": orDefault(c.Pending, c.Address), "SentTo": c.Pending,
		"Avatar": githubAvatarURL(p), "Initial": loginInitial(p.Login), "Login": p.Login,
	})
}

func (s *Server) handleEmailStatus(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireEmailGate(w, r)
	if !ok {
		return
	}
	c, err := s.contactFor(p)
	if err != nil {
		http.Error(w, "relay unreachable", http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]string{"confirmed": c.confirmed(), "pending": c.Pending})
}

func (s *Server) postContactRelay(w http.ResponseWriter, path string, payload any, withRetryAfter bool) ([]byte, bool) {
	resp, err := s.adminReq(http.MethodPost, path, nil, payload)
	if err != nil {
		writeErrorJSON(w, http.StatusBadGateway, "relay_unreachable", nil)
		return nil, false
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		var extra map[string]any
		if withRetryAfter {
			if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
				extra = map[string]any{"retry_after": secs}
			}
		}
		writeErrorJSON(w, resp.StatusCode, relayErrorToken(resp.StatusCode, body), extra)
		return nil, false
	}
	return body, true
}

func (s *Server) handleEmailSend(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireEmailGate(w, r)
	if !ok {
		return
	}
	var in struct {
		Address string `json:"address"`
		Next    string `json:"next"`
	}
	if r.Body != nil {
		json.NewDecoder(r.Body).Decode(&in)
	}
	body, ok := s.postContactRelay(w, "/admin/contact-email/send", map[string]string{
		"provider": p.Provider, "subject": p.Subject, "login": p.Login,
		"address": in.Address, "next": safeNext(in.Next),
	}, true)
	if !ok {
		return
	}
	var sent struct {
		ID        int       `json:"id"`
		Token     string    `json:"token"`
		Address   string    `json:"address"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(body, &sent); err != nil || sent.Token == "" {
		writeErrorJSON(w, http.StatusBadGateway, "relay_error", nil)
		return
	}
	origin := s.requestOrigin(r)
	message, err := confirmMail(p.Login, sent.Address, origin, origin+"/auth/email/confirm?t="+url.QueryEscape(sent.Token))
	if err == nil {
		err = s.mail.Send(sent.Address, message)
	}
	outcome := "/admin/contact-email/sent"
	if err != nil {
		log.Printf("portal: confirmation mail for %s: %s", p.Login, mailError(err, sent.Address))
		outcome = "/admin/contact-email/failed"
	} else {
		log.Printf("portal: confirmation mail for %s sent", p.Login)
	}
	if resp, rerr := s.adminReq(http.MethodPost, outcome, nil, map[string]int{"id": sent.ID}); rerr == nil {
		resp.Body.Close()
	} else {
		log.Printf("portal: confirmation link %d: relay unreachable recording %s", sent.ID, outcome)
	}
	if err != nil {
		writeErrorJSON(w, http.StatusBadGateway, "mail-failed", nil)
		return
	}
	writeJSON(w, map[string]any{"address": sent.Address, "expires_at": sent.ExpiresAt})
}

func (s *Server) handleEmailCancel(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireEmailGate(w, r)
	if !ok {
		return
	}
	resp, err := s.adminReq(http.MethodPost, "/admin/contact-email/cancel", nil, map[string]string{"provider": p.Provider, "subject": p.Subject})
	if err != nil {
		writeErrorJSON(w, http.StatusBadGateway, "relay_unreachable", nil)
		return
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		writeErrorJSON(w, http.StatusBadGateway, "relay_error", nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleEmailConfirm renders the confirmation page (GET, read-only for mail
// scanners) and consumes the confirmation token on POST. No session required.
func (s *Server) handleEmailConfirm(w http.ResponseWriter, r *http.Request) {
	if !s.oauthEnabled() {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodPost {
		s.confirmEmail(w, r)
		return
	}
	token := strings.TrimSpace(r.URL.Query().Get("t"))
	data := map[string]any{"Req": "unknown", "Host": s.publicHost(r)}
	if token != "" {
		resp, err := s.adminReq(http.MethodPost, "/admin/contact-email/peek", nil, map[string]string{"token": token})
		if err != nil {
			http.Error(w, "relay unreachable", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		var link struct{ State, Login, Address string }
		switch resp.StatusCode {
		case http.StatusOK:
			json.NewDecoder(resp.Body).Decode(&link)
			data["Req"], data["Login"], data["Address"], data["Token"] = link.State, link.Login, link.Address, token
		case http.StatusNotFound:
		default:
			http.Error(w, "relay admin error", http.StatusBadGateway)
			return
		}
	}
	s.render(w, "email-confirm.html", data)
}

func (s *Server) confirmEmail(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token string `json:"token"`
	}
	if r.Body != nil {
		json.NewDecoder(r.Body).Decode(&in)
	}
	tok := strings.TrimSpace(in.Token)
	if tok == "" {
		writeErrorJSON(w, http.StatusBadRequest, "token-unknown", nil)
		return
	}
	body, ok := s.postContactRelay(w, "/admin/contact-email/confirm", map[string]string{"token": tok}, false)
	if !ok {
		return
	}
	var link struct{ Provider, Subject, Next string }
	json.Unmarshal(body, &link)
	next := ""
	if p := s.principalFrom(r); p != nil && p.Provider == link.Provider && p.Subject == link.Subject {
		next = safeNext(link.Next)
	}
	writeJSON(w, map[string]string{"next": next})
}

const confirmMailSubject = "确认你的 wanctl 邮箱 · Confirm your email"

var confirmMailPage = template.Must(template.ParseFS(assets, "web/mail-confirm.html"))

func confirmMail(login, address, origin, link string) (mailContent, error) {
	host := urlHost(origin, origin)
	var page bytes.Buffer
	if err := confirmMailPage.Execute(&page, struct{ Login, Address, Host, Link string }{login, address, host, link}); err != nil {
		return mailContent{}, err
	}
	text := fmt.Sprintf("确认你的邮箱 · Confirm your email\n\n"+
		"GitHub 账号 %[1]s 在 %[3]s 填了这个邮箱 %[2]s，打开下面的链接确认：\n"+
		"The GitHub account %[1]s gave %[2]s as its email on %[3]s. Open this link to confirm:\n\n"+
		"%[4]s\n\n"+
		"链接 24 小时内有效。不是你填的，忽略这封信即可。\n"+
		"The link works for 24 hours. If this wasn't you, ignore this mail.\n", login, address, host, link)
	return mailContent{subject: confirmMailSubject, text: text, html: page.String()}, nil
}

// contactAccountEnabled blocks disabled accounts from using the email door
// while still allowing pending applicants through.
func (s *Server) contactAccountEnabled(w http.ResponseWriter, p *principal) bool {
	_, _, status, _ := s.resolveNamespace(p)
	switch status {
	case resolveOK, resolveNeedsEmail, resolvePending:
		return true
	case resolveDisabled:
		writeErrorJSON(w, http.StatusForbidden, accountDisabledBody, nil)
	case resolveConflict:
		writeErrorJSON(w, http.StatusConflict, "identity-conflict", nil)
	default:
		writeErrorJSON(w, http.StatusBadGateway, "relay_unreachable", nil)
	}
	return false
}
