package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"wanctl/internal/protocol"
	"wanctl/internal/relay"
)

func waitHTTPReady(t *testing.T, proc *managedProc, rawURL string, wantStatus int) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	client := &http.Client{Timeout: 500 * time.Millisecond}
	for time.Now().Before(deadline) {
		if dead, err := proc.exited(); dead {
			t.Fatalf("%s exited early (%v):\n%s", proc.name, err, proc.out.String())
		}
		resp, err := client.Get(rawURL)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == wantStatus {
				return
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("%s did not become ready at %s:\n%s", proc.name, rawURL, proc.out.String())
}

// TestL3_SatellitePrimaryPortalMultiProcess boots the real production topology
// as separate OS processes using the compiled wanctl binary:
//
//	Postgres (isolated schema)
//	  <- primary `wanctl relay` (WANCTL_PORTAL_NS=portal, WANCTL_NODE_ID=tchk)
//	  <- satellite `wanctl relay` (WANCTL_UPSTREAM_RELAY, WANCTL_NODE_ID=ls)
//	  <- `wanctl portal` (WANCTL_PORTAL_TOKEN, RELAY_ADMIN_URL, WANCTL_RELAY)
//	  <- `wanctl agent` (WANCTL_RELAY_NODE=ls, --mode normal)
//	  <- `wanctl` CLI controller (trust, pair, exec through satellite)
//
// In CI (`WANCTL_REQUIRE_POSTGRES=1`), missing WANCTL_TEST_POSTGRES fails hard
// instead of skipping silently.
func TestL3_SatellitePrimaryPortalMultiProcess(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("WANCTL_TEST_POSTGRES"))
	if dsn == "" {
		if os.Getenv("WANCTL_REQUIRE_POSTGRES") == "1" {
			t.Fatal("WANCTL_REQUIRE_POSTGRES=1 but WANCTL_TEST_POSTGRES is unset")
		}
		t.Skip("set WANCTL_TEST_POSTGRES to run real-Postgres multi-process Primary+Satellite+Portal L3 smoke")
	}

	root := t.TempDir()
	binPath := buildWanctlShared(t)

	// Isolated PostgreSQL schema with migrated tables + alice & portal tokens.
	schema := "l3_sat_portal_" + strings.ReplaceAll(time.Now().Format("150405.000000"), ".", "")
	baseDB, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	if _, err := baseDB.Exec("CREATE SCHEMA " + schema); err != nil {
		baseDB.Close()
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = baseDB.Exec("DROP SCHEMA " + schema + " CASCADE")
		_ = baseDB.Close()
	})
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse WANCTL_TEST_POSTGRES: %v", err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	schemaDSN := u.String()

	pg, err := relay.OpenPG(schemaDSN)
	if err != nil {
		t.Fatalf("relay.OpenPG: %v", err)
	}
	if _, err := baseDB.Exec("INSERT INTO " + schema + ".users (provider, provider_subject, namespace, name, role) VALUES ('header','alice@example.com','alice','Alice','user')"); err != nil {
		pg.Close()
		t.Fatalf("seed alice user: %v", err)
	}
	aliceTok, err := pg.IssueToken("alice", "l3-alice", 0)
	if err != nil {
		pg.Close()
		t.Fatalf("issue alice token: %v", err)
	}
	portalTok, err := pg.IssueToken("portal", "l3-portal", 0)
	if err != nil {
		pg.Close()
		t.Fatalf("issue portal token: %v", err)
	}
	pg.Close()

	const adminSecret = "l3-satellite-portal-admin-secret-32bytes"
	primaryAddr := allocLoopbackAddr(t)
	satAddr := allocLoopbackAddr(t)
	portalAddr := allocLoopbackAddr(t)
	primaryURL := "http://" + primaryAddr
	satURL := "http://" + satAddr
	portalURL := "http://" + portalAddr

	mkDirs := func(prefix string) (string, string) {
		h := filepath.Join(root, prefix+"-home")
		c := filepath.Join(root, prefix+"-cfg")
		for _, d := range []string{h, c} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		return h, c
	}

	// 1. Start primary relay (Postgres-backed, WANCTL_PORTAL_NS=portal).
	pHome, pCfg := mkDirs("primary")
	primaryProc := startManagedProcess(t, "primary-relay", binPath,
		buildIsolatedEnv(pHome, pCfg,
			"DATABASE_URL="+schemaDSN,
			"WANCTL_ADMIN_SECRET="+adminSecret,
			"WANCTL_PORTAL_NS=portal",
			"WANCTL_NODE_ID=tchk",
			"WANCTL_NODE_REGION=hk",
			"WANCTL_PUBLIC_URL="+primaryURL,
			"WANCTL_PUBLIC_ORIGIN="+primaryURL,
		),
		"relay", "--addr", primaryAddr,
	)
	waitHTTPReady(t, primaryProc, primaryURL+"/healthz", http.StatusOK)

	// 2. Start satellite relay (ls, DB-less upstream store).
	sHome, sCfg := mkDirs("satellite")
	satProc := startManagedProcess(t, "sat-relay", binPath,
		buildIsolatedEnv(sHome, sCfg,
			"WANCTL_UPSTREAM_RELAY="+primaryURL,
			"WANCTL_ADMIN_SECRET="+adminSecret,
			"WANCTL_PORTAL_NS=portal",
			"WANCTL_NODE_ID=ls",
			"WANCTL_NODE_REGION=cn",
			"WANCTL_PUBLIC_URL="+satURL,
		),
		"relay", "--addr", satAddr,
	)
	waitHTTPReady(t, satProc, satURL+"/healthz", http.StatusOK)

	// 3. Generate portal identity first so we know its fingerprint for the agent,
	// then start real `wanctl portal` process.
	portHome, portCfg := mkDirs("portal")
	portEnv := buildIsolatedEnv(portHome, portCfg,
		"RELAY_ADMIN_URL="+primaryURL,
		"WANCTL_RELAY="+primaryURL,
		"WANCTL_ADMIN_SECRET="+adminSecret,
		"WANCTL_PORTAL_TOKEN="+portalTok,
		"PORTAL_USER_HEADER=X-Auth-Request-Email",
		"WANCTL_TRANSPORT=http",
		"PORTAL_PUBLIC_ORIGIN="+portalURL,
	)
	portIDOut, portIDErr, code := runCLI(t, binPath, portEnv, "id")
	if code != 0 {
		t.Fatalf("portal `wanctl id` = code %d out=%q err=%q", code, portIDOut, portIDErr)
	}
	fpLineRe := regexp.MustCompile(`fingerprint:\s+(SHA256:\S+)`)
	portFPMatch := fpLineRe.FindStringSubmatch(portIDOut)
	if len(portFPMatch) != 2 {
		t.Fatalf("could not parse portal fingerprint:\n%s", portIDOut)
	}
	portalFP := portFPMatch[1]

	portalProc := startManagedProcess(t, "portal", binPath, portEnv, "portal", "--addr", portalAddr)
	waitHTTPReady(t, portalProc, portalURL+"/healthz", http.StatusOK)

	// 4. Start real `wanctl agent` pinned to satellite node `ls`, normal mode, trusting portalFP.
	agHome, agCfg := mkDirs("agent")
	agEnv := buildIsolatedEnv(agHome, agCfg,
		"WANCTL_RELAY_NODE=ls",
		"WANCTL_PORTAL="+portalURL,
	)
	_, _, code = runCLI(t, binPath, agEnv, "portal-admins", "add", "--fingerprints", portalFP)
	if code != 0 {
		t.Fatalf("agent `wanctl portal-admins add` failed with code %d", code)
	}
	agIDOut, _, code := runCLI(t, binPath, agEnv, "id")
	if code != 0 {
		t.Fatalf("agent `wanctl id` failed with code %d", code)
	}
	devIDMatch := regexp.MustCompile(`device ID:\s+(\S+)`).FindStringSubmatch(agIDOut)
	agFPMatch := fpLineRe.FindStringSubmatch(agIDOut)
	if len(devIDMatch) != 2 || len(agFPMatch) != 2 {
		t.Fatalf("could not parse agent id/fp:\n%s", agIDOut)
	}
	agentDevID, agentFP := devIDMatch[1], agFPMatch[1]

	agProc := startManagedProcess(t, "agent", binPath, agEnv,
		"agent", "--relay", primaryURL, "--token", aliceTok,
		"--name", "sat-box", "--mode", "normal", "--transport", "http",
	)
	t.Cleanup(agProc.stop)

	// Wait until primary /resolve routes agentDevID to satellite `ls`.
	deadline := time.Now().Add(8 * time.Second)
	probeClient := &http.Client{Timeout: time.Second}
	routedToLS := false
	for time.Now().Before(deadline) {
		if dead, err := agProc.exited(); dead {
			t.Fatalf("agent exited early (%v):\n%s", err, agProc.out.String())
		}
		req, _ := http.NewRequest(http.MethodGet, primaryURL+"/resolve?target=alice/"+agentDevID, nil)
		req.Header.Set("Authorization", "Bearer "+aliceTok)
		resp, err := probeClient.Do(req)
		if err == nil {
			var res protocol.NodeResolveResponse
			_ = json.NewDecoder(resp.Body).Decode(&res)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK && res.NodeID == "ls" && res.NodeURL == satURL {
				routedToLS = true
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	if !routedToLS {
		t.Fatalf("agent did not route onto satellite ls\nprimary:\n%s\nsat:\n%s\nagent:\n%s",
			primaryProc.out.String(), satProc.out.String(), agProc.out.String())
	}

	var csrfCookie *http.Cookie
	portalReq := func(method, path string, body any) (int, []byte) {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			rdr = bytes.NewReader(raw)
		}
		req, _ := http.NewRequest(method, portalURL+path, rdr)
		req.Header.Set("X-Auth-Request-Email", "alice@example.com")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if method != http.MethodGet {
			req.Header.Set("Origin", portalURL)
			if csrfCookie != nil {
				req.AddCookie(csrfCookie)
				req.Header.Set("X-CSRF-Token", csrfCookie.Value)
			}
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("portal %s %s: %v", method, path, err)
		}
		for _, c := range resp.Cookies() {
			if c.Name == "wanctl_csrf" {
				csrfCookie = c
			}
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp.StatusCode, raw
	}

	// 5. Portal /api/devices/console MUST return 200 (this is what returned 502 in production!).
	status, raw := portalReq(http.MethodGet, "/api/devices/console?device="+agentDevID, nil)
	if status != http.StatusOK {
		t.Fatalf("portal GET /api/devices/console = %d %q, want 200\nportal:\n%s\nsat:\n%s\nprimary:\n%s",
			status, string(raw), portalProc.out.String(), satProc.out.String(), primaryProc.out.String())
	}

	// 6. CLI controller trusts server and runs `wanctl pair`, then Portal approves it.
	ctlHome, ctlCfg := mkDirs("ctl")
	ctlEnv := buildIsolatedEnv(ctlHome, ctlCfg,
		"WANCTL_RELAY="+primaryURL,
		"WANCTL_TOKEN="+aliceTok,
		"WANCTL_TRANSPORT=http",
		"WANCTL_LABEL=l3-sat-ctl",
	)
	ctlIDOut, _, code := runCLI(t, binPath, ctlEnv, "id")
	if code != 0 {
		t.Fatalf("ctl id failed: %d", code)
	}
	ctlFPMatch := fpLineRe.FindStringSubmatch(ctlIDOut)
	if len(ctlFPMatch) != 2 {
		t.Fatalf("parse ctl fp:\n%s", ctlIDOut)
	}
	ctlFP := ctlFPMatch[1]

	_, pinErr, code := runCLI(t, binPath, ctlEnv, "trust", "server", "--target", "alice/"+agentDevID, "--fingerprint", agentFP)
	if code != 0 {
		t.Fatalf("ctl trust server failed (%d): %s", code, pinErr)
	}
	type pairRes struct {
		out, err string
		code     int
		runErr   error
	}
	pairCh := make(chan pairRes, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binPath, "pair", agentDevID)
		cmd.Env = ctlEnv
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		err := cmd.Run()
		code := 0
		if err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				code = ee.ExitCode()
				err = nil
			}
		}
		pairCh <- pairRes{out: outBuf.String(), err: errBuf.String(), code: code, runErr: err}
	}()

	// Portal /api/pending must surface the pending pairing from satellite `ls`.
	pendDeadline := time.Now().Add(6 * time.Second)
	foundPend := false
	for time.Now().Before(pendDeadline) {
		status, raw = portalReq(http.MethodGet, "/api/pending", nil)
		if status == http.StatusOK && strings.Contains(string(raw), ctlFP) {
			foundPend = true
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if !foundPend {
		t.Fatalf("portal GET /api/pending never surfaced pending pairing for %s (last=%d %q)", ctlFP, status, string(raw))
	}

	// Portal approves pairing + switches mode to bypass.
	status, raw = portalReq(http.MethodPost, "/api/devices/pair", map[string]string{
		"device": agentDevID, "fp": ctlFP, "verdict": "y",
	})
	if status != http.StatusOK {
		t.Fatalf("portal POST /api/devices/pair = %d %q, want 200", status, string(raw))
	}
	select {
	case pr := <-pairCh:
		if pr.runErr != nil || pr.code != 0 {
			t.Fatalf("ctl pair after portal approval = err=%v code=%d out=%q errOut=%q", pr.runErr, pr.code, pr.out, pr.err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("ctl pair did not finish after portal approval")
	}
	status, raw = portalReq(http.MethodPost, "/api/devices/mode", map[string]string{
		"device": agentDevID, "mode": "bypass",
	})
	if status != http.StatusOK {
		t.Fatalf("portal POST /api/devices/mode = %d %q, want 200", status, string(raw))
	}

	// 7. Now CLI exec runs end-to-end through satellite `ls`.
	execOut, execErr, code := runCLI(t, binPath, ctlEnv, "exec", "--target", agentDevID, "echo l3-sat-portal-ok")
	if code != 0 || strings.TrimSpace(execOut) != "l3-sat-portal-ok" {
		t.Fatalf("ctl exec = code %d out=%q err=%q", code, execOut, execErr)
	}
}
