package portal

import (
	"bytes"
	"encoding/json"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"

	"wanctl/internal/relay"
)

// extractAllByAttr finds all HTML elements whose start tag carries attr="value"
// (handling whitespace and additional attributes) and returns their unescaped
// inner text. Used to enforce exact DOM selector contracts for downstream
// scrapers (such as ibuki) without introducing third-party HTML dependencies.
func extractAllByAttr(doc, attr, val string) []string {
	pat := regexp.MustCompile(`<([a-zA-Z0-9]+)\b[^>]*\b` + regexp.QuoteMeta(attr) + `="` + regexp.QuoteMeta(val) + `"[^>]*>([^<]*)</([a-zA-Z0-9]+)>`)
	matches := pat.FindAllStringSubmatch(doc, -1)
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if strings.EqualFold(m[1], m[3]) {
			out = append(out, strings.TrimSpace(html.UnescapeString(m[2])))
		}
	}
	return out
}

func extractByAttr(t *testing.T, doc, attr, val string) string {
	t.Helper()
	hits := extractAllByAttr(doc, attr, val)
	if len(hits) != 1 {
		t.Fatalf("expected exactly 1 HTML element with %s=%q, found %d (%v)\ndoc:\n%s", attr, val, len(hits), hits, doc)
	}
	return hits[0]
}

func TestEnrollContract_UnauthenticatedRedirectsPreservingNext(t *testing.T) {
	f := newPortalRelayFixture(t, true)
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	// Desktop GET /enroll without session redirects to /auth/login?next=%2Fenroll.
	resp, err := client.Get(f.portalSrv.URL + "/enroll")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("unauthenticated GET /enroll = %d, want 303", resp.StatusCode)
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parse Location %q: %v", resp.Header.Get("Location"), err)
	}
	if loc.Path != "/auth/login" || loc.Query().Get("next") != "/enroll" {
		t.Fatalf("redirect = %q, want /auth/login?next=/enroll", resp.Header.Get("Location"))
	}

	// Login page preserves next=/enroll in its /auth/github link.
	loginResp, err := client.Get(f.portalSrv.URL + loc.RequestURI())
	if err != nil {
		t.Fatal(err)
	}
	loginBody, _ := io.ReadAll(loginResp.Body)
	loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s = %d", loc.RequestURI(), loginResp.StatusCode)
	}
	if !strings.Contains(string(loginBody), `/auth/github?next=%2Fenroll`) {
		t.Fatalf("login page lost next=/enroll in /auth/github href:\n%s", loginBody)
	}

	// Starting OAuth at /auth/github?next=%2Fenroll preserves next=/enroll inside the signed state cookie.
	startResp, err := client.Get(f.portalSrv.URL + "/auth/github?next=%2Fenroll")
	if err != nil {
		t.Fatal(err)
	}
	startResp.Body.Close()
	if startResp.StatusCode != http.StatusFound {
		t.Fatalf("GET /auth/github = %d, want 302", startResp.StatusCode)
	}
	probeReq := httptest.NewRequest(http.MethodGet, "/auth/callback", nil)
	for _, c := range startResp.Cookies() {
		probeReq.AddCookie(c)
	}
	st, err := f.portal.readStateCookie(probeReq)
	if err != nil {
		t.Fatalf("readStateCookie: %v", err)
	}
	if st.Next != "/enroll" {
		t.Fatalf("OAuth state cookie next = %q, want /enroll", st.Next)
	}

	// Header-mode portal without SSO header returns 401 (never renders enroll HTML).
	hdrFixture := newPortalRelayFixture(t, false)
	hdrResp, hdrRaw := hdrFixture.doPortal(t, http.MethodGet, "/enroll", nil, "", nil)
	if hdrResp.StatusCode != http.StatusUnauthorized || strings.Contains(string(hdrRaw), `id="acode"`) {
		t.Fatalf("header mode unauthenticated GET /enroll = %d %q, want 401 without acode", hdrResp.StatusCode, string(hdrRaw))
	}
}

func TestEnrollContract_DesktopDOMAndPortalFPToRelay(t *testing.T) {
	store := newContractAdminStore()
	store.seedUser("github", "8437", contractIdentity{
		Namespace: "octocat",
		Role:      "user",
		Email:     "octocat@example.com",
		Confirmed: true,
	})

	r := relay.New(relay.EnvTokenStore("wanctl_seed_0000000000000000000000000000000000000001:octocat"))
	r.SetAdmin(store)
	r.SetAdminSecret(contractAdminSecret)
	r.SetPortalNS("portal")
	realRelayHandler := r.Handler()

	// Spy wrapper around the real relay handler so we verify the exact request
	// portal sends to /admin/enroll/mint while still executing the real relay.
	var (
		mu             sync.Mutex
		mintCalls      int
		mintSecret     string
		mintReqBody    map[string]string
		mintedFromBody string
	)
	relaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/admin/enroll/mint" {
			rawReq, _ := io.ReadAll(req.Body)
			req.Body = io.NopCloser(bytes.NewReader(rawReq))

			rec := httptest.NewRecorder()
			realRelayHandler.ServeHTTP(rec, req)

			var parsedReq map[string]string
			_ = json.Unmarshal(rawReq, &parsedReq)
			var parsedResp struct {
				Code string `json:"code"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &parsedResp)

			mu.Lock()
			mintCalls++
			mintSecret = req.Header.Get("X-Admin-Secret")
			mintReqBody = parsedReq
			mintedFromBody = parsedResp.Code
			mu.Unlock()

			for k, vals := range rec.Header() {
				for _, v := range vals {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
			return
		}
		realRelayHandler.ServeHTTP(w, req)
	}))
	t.Cleanup(relaySrv.Close)

	portalID := newContractIdentity(t)
	s := New(Config{
		RelayAdminURL:      relaySrv.URL,
		RelayDialURL:       strings.Replace(relaySrv.URL, "http://", "ws://", 1),
		AdminSecret:        contractAdminSecret,
		Identity:           portalID,
		GitHubClientID:     "enroll-contract-client",
		GitHubClientSecret: "enroll-contract-secret",
		SessionSecret:      "wanctl_enroll_contract_session_secret_0123456789",
	})
	portalSrv := httptest.NewServer(s.Handler())
	t.Cleanup(portalSrv.Close)

	sessVal, err := s.encodeSession(&principal{
		Provider: providerGitHub,
		Subject:  "8437",
		Login:    "octocat",
		Name:     "Octo Cat",
		Issued:   1,
		Expires:  4102444800, // 2100-01-01 UTC
	})
	if err != nil {
		t.Fatal(err)
	}

	req, err := http.NewRequest(http.MethodGet, portalSrv.URL+"/enroll", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sessVal})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	rawHTML, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated GET /enroll = %d %s", resp.StatusCode, rawHTML)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("Content-Type = %q, want text/html", ct)
	}

	// Verify /admin/enroll/mint wire contract.
	mu.Lock()
	gotCalls, gotSecret, gotBody, gotMinted := mintCalls, mintSecret, mintReqBody, mintedFromBody
	mu.Unlock()
	if gotCalls != 1 {
		t.Fatalf("/admin/enroll/mint calls = %d, want 1", gotCalls)
	}
	if gotSecret != contractAdminSecret {
		t.Fatalf("X-Admin-Secret = %q, want configured secret", gotSecret)
	}
	if gotBody["namespace"] != "octocat" || gotBody["portal_fp"] != portalID.Fingerprint {
		t.Fatalf("/admin/enroll/mint request body = %+v, want namespace=octocat portal_fp=%s", gotBody, portalID.Fingerprint)
	}
	if gotMinted == "" {
		t.Fatal("real relay minted an empty code")
	}

	// Verify exact DOM selectors downstream scrapers (ibuki) depend on.
	doc := string(rawHTML)
	gotCode := extractByAttr(t, doc, "id", "acode")
	if gotCode != gotMinted {
		t.Fatalf(`#acode = %q, want minted code %q`, gotCode, gotMinted)
	}
	if !regexp.MustCompile(`^[A-Z2-9]{4}-[A-Z2-9]{4}$`).MatchString(gotCode) {
		t.Fatalf(`#acode = %q does not match XXXX-XXXX format`, gotCode)
	}

	gotFP := extractByAttr(t, doc, "class", "fp")
	if gotFP != portalID.Fingerprint {
		t.Fatalf(`.fp = %q, want portal fingerprint %q`, gotFP, portalID.Fingerprint)
	}

	monoTexts := extractAllByAttr(doc, "class", "mono")
	foundNS := false
	for _, txt := range monoTexts {
		if txt == "octocat" {
			foundNS = true
			break
		}
	}
	if !foundNS {
		t.Fatalf(`.mono elements = %v, want namespace "octocat" present`, monoTexts)
	}
	if !strings.Contains(doc, `<b class="mono">octocat</b>`) {
		t.Fatalf(`desktop enroll HTML missing <b class="mono">octocat</b>`)
	}
	if strings.Contains(doc, "wanctl://enroll") {
		t.Fatal("desktop GET /enroll must not render mobile return URL")
	}

	// End-to-end check: scraped #acode redeems at real relay /enroll/exchange with matching portal_fp.
	exResp, err := http.Post(relaySrv.URL+"/enroll/exchange", "application/json", strings.NewReader(`{"code":"`+gotCode+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer exResp.Body.Close()
	if exResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(exResp.Body)
		t.Fatalf("exchange scraped code = %d %s", exResp.StatusCode, b)
	}
	var ex struct {
		Token     string `json:"token"`
		Namespace string `json:"namespace"`
		PortalFP  string `json:"portal_fp"`
	}
	if err := json.NewDecoder(exResp.Body).Decode(&ex); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(ex.Token, "wanctl_") || ex.Namespace != "octocat" || ex.PortalFP != portalID.Fingerprint {
		t.Fatalf("exchange payload = %+v", ex)
	}
}

func TestEnrollContract_MintFailureReturns502WithoutCode(t *testing.T) {
	f := newPortalRelayFixture(t, false)
	f.store.seedUser("header", "alice@example.com", contractIdentity{Namespace: "alice", Role: "user", Confirmed: true})
	// Force /admin/enroll/mint to reject by corrupting portal's fingerprint to an invalid format.
	f.portal.fp = "not-a-valid-fingerprint"

	resp, raw := f.doPortal(t, http.MethodGet, "/enroll", nil, "alice@example.com", nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("mint failure GET /enroll = %d %s, want 502", resp.StatusCode, raw)
	}
	if strings.Contains(string(raw), `id="acode"`) {
		t.Fatalf("mint failure rendered acode element: %s", raw)
	}
}
