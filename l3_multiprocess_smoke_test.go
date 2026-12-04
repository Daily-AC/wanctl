package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type l3SyncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *l3SyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *l3SyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type managedProc struct {
	name string
	cmd  *exec.Cmd
	out  *l3SyncBuffer
	done chan error
}

func startManagedProcess(t *testing.T, name, bin string, env []string, args ...string) *managedProc {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Env = env
	out := &l3SyncBuffer{}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Start(); err != nil {
		t.Fatalf("start %s: %v", name, err)
	}
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
		close(done)
	}()
	p := &managedProc{name: name, cmd: cmd, out: out, done: done}
	t.Cleanup(func() {
		p.stop()
	})
	return p
}

func (p *managedProc) stop() {
	if p.cmd.Process == nil {
		return
	}
	select {
	case <-p.done:
		return
	default:
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
		return
	case <-time.After(2 * time.Second):
	}
	_ = p.cmd.Process.Kill()
	<-p.done
}

func (p *managedProc) exited() (bool, error) {
	select {
	case err := <-p.done:
		return true, err
	default:
		return false, nil
	}
}

func allocLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate loopback port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func buildIsolatedEnv(homeDir, cfgDir string, extra ...string) []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + homeDir,
		"XDG_CONFIG_HOME=" + cfgDir,
		"WANCTL_CONFIG_DIR=" + cfgDir,
		"WANCTL_AUTO_UPDATE=0",
		"TERM=dumb",
		"NO_COLOR=1",
	}
	if tmp := os.Getenv("TMPDIR"); tmp != "" {
		env = append(env, "TMPDIR="+tmp)
	}
	return append(env, extra...)
}

func runCLI(t *testing.T, bin string, env []string, args ...string) (stdout, stderr string, exitCode int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = env
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err == nil {
		return outBuf.String(), errBuf.String(), 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return outBuf.String(), errBuf.String(), ee.ExitCode()
	}
	t.Fatalf("exec wanctl %v failed unexpectedly: %v\nstdout: %s\nstderr: %s", args, err, outBuf.String(), errBuf.String())
	return "", "", -1
}

func waitRelayHealthy(t *testing.T, proc *managedProc, addr string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	client := &http.Client{Timeout: 500 * time.Millisecond}
	url := "http://" + addr + "/healthz"
	for time.Now().Before(deadline) {
		if dead, err := proc.exited(); dead {
			t.Fatalf("wanctl relay exited early (%v):\n%s", err, proc.out.String())
		}
		resp, err := client.Get(url)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("wanctl relay did not become healthy at %s:\n%s", url, proc.out.String())
}

// TestL3_MultiProcessBinarySmoke compiles the real wanctl binary once and
// drives separate OS processes (wanctl relay, wanctl agent, wanctl CLI
// invocations) end-to-end across BOTH HTTP long-poll and WebSocket transports.
func TestL3_MultiProcessBinarySmoke(t *testing.T) {
	root := t.TempDir()
	binName := "wanctl"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(root, binName)
	buildCmd := exec.Command("go", "build", "-o", binPath, ".")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build wanctl binary: %v\n%s", err, out)
	}

	const smokeToken = "wanctl_l3_smoke_token_0000000000000000000001"
	relayAddr := allocLoopbackAddr(t)
	relayHome := filepath.Join(root, "relay-home")
	relayCfg := filepath.Join(root, "relay-cfg")
	for _, d := range []string{relayHome, relayCfg} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	relayEnv := buildIsolatedEnv(relayHome, relayCfg, "WANCTL_TOKENS="+smokeToken+":teamA")
	relayProc := startManagedProcess(t, "relay", binPath, relayEnv, "relay", "--addr", relayAddr)
	waitRelayHealthy(t, relayProc, relayAddr)

	relayWSURL := "ws://" + relayAddr
	trustPromptRe := regexp.MustCompile(`wanctl trust server --target "([^"]+)" --fingerprint "(SHA256:[^"]+)"`)
	readMetaRe := regexp.MustCompile(`lines 1-3 of 3, sha256 ([0-9a-f]{64}), truncated=no`)
	fpLineRe := regexp.MustCompile(`fingerprint:\s+(SHA256:\S+)`)

	for _, tr := range []string{"http", "ws"} {
		tr := tr
		t.Run("transport="+tr, func(t *testing.T) {
			subRoot := t.TempDir()
			agentHome := filepath.Join(subRoot, "agent-home")
			agentCfg := filepath.Join(subRoot, "agent-cfg")
			ctlHome := filepath.Join(subRoot, "ctl-home")
			ctlCfg := filepath.Join(subRoot, "ctl-cfg")
			workDir := filepath.Join(subRoot, "work")
			for _, d := range []string{agentHome, agentCfg, ctlHome, ctlCfg, workDir} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}

			devName := "smoke-" + tr
			agentEnv := buildIsolatedEnv(agentHome, agentCfg)
			ctlEnv := buildIsolatedEnv(
				ctlHome, ctlCfg,
				"WANCTL_RELAY="+relayWSURL,
				"WANCTL_TOKEN="+smokeToken,
				"WANCTL_TRANSPORT="+tr,
				"WANCTL_LABEL=l3-smoke-controller-"+tr,
			)

			// 1. `wanctl id` on controller and agent.
			ctlIDOut, ctlIDErr, code := runCLI(t, binPath, ctlEnv, "id")
			if code != 0 || !strings.Contains(ctlIDOut, "device ID:") || !fpLineRe.MatchString(ctlIDOut) {
				t.Fatalf("controller `wanctl id` = code %d stdout=%q stderr=%q", code, ctlIDOut, ctlIDErr)
			}
			agentIDOut, agentIDErr, code := runCLI(t, binPath, agentEnv, "id")
			if code != 0 {
				t.Fatalf("agent `wanctl id` = code %d stdout=%q stderr=%q", code, agentIDOut, agentIDErr)
			}
			agentFPMatch := fpLineRe.FindStringSubmatch(agentIDOut)
			if len(agentFPMatch) != 2 {
				t.Fatalf("could not parse agent fingerprint from `wanctl id`:\n%s", agentIDOut)
			}
			expectedAgentFP := agentFPMatch[1]

			// 2. Spawn separate OS process for `wanctl agent` and wait for `wanctl peers`.
			agentProc := startManagedProcess(t, "agent-"+tr, binPath, agentEnv,
				"agent", "--relay", relayWSURL, "--token", smokeToken,
				"--name", devName, "--yes", "--mode", "bypass", "--transport", tr,
			)
			t.Cleanup(agentProc.stop)

			peersReady := false
			deadline := time.Now().Add(5 * time.Second)
			var lastPeersOut, lastPeersErr string
			for time.Now().Before(deadline) {
				if dead, err := agentProc.exited(); dead {
					t.Fatalf("wanctl agent exited early (%v):\n%s\nrelay:\n%s", err, agentProc.out.String(), relayProc.out.String())
				}
				out, errOut, c := runCLI(t, binPath, ctlEnv, "peers")
				lastPeersOut, lastPeersErr = out, errOut
				if c == 0 && strings.Contains(out, devName) {
					peersReady = true
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			if !peersReady {
				t.Fatalf("device %q did not appear in `wanctl peers` (last stdout=%q stderr=%q)\nagent:\n%s\nrelay:\n%s",
					devName, lastPeersOut, lastPeersErr, agentProc.out.String(), relayProc.out.String())
			}

			// 3. First-seen refusal -> `wanctl trust server` -> verify pin succeeds.
			_, refuseErr, code := runCLI(t, binPath, ctlEnv, "exec", "--target", devName, "echo before-pin")
			if code == 0 || !strings.Contains(refuseErr, "DEVICE IDENTITY CONFIRMATION REQUIRED") {
				t.Fatalf("first-seen exec expected refusal, got code=%d stderr=%q", code, refuseErr)
			}
			m := trustPromptRe.FindStringSubmatch(refuseErr)
			if len(m) != 3 {
				t.Fatalf("first-seen refusal missing canonical trust command:\n%s", refuseErr)
			}
			canonicalTarget, presentedFP := m[1], m[2]
			if presentedFP != expectedAgentFP {
				t.Fatalf("presented fingerprint %q != agent `wanctl id` fingerprint %q", presentedFP, expectedAgentFP)
			}

			pinOut, pinErr, code := runCLI(t, binPath, ctlEnv, "trust", "server", "--target", canonicalTarget, "--fingerprint", presentedFP)
			if code != 0 || !strings.Contains(pinOut, "pinned device") {
				t.Fatalf("`wanctl trust server` = code %d stdout=%q stderr=%q", code, pinOut, pinErr)
			}
			trustListOut, trustListErr, code := runCLI(t, binPath, ctlEnv, "trust", "servers")
			if code != 0 || !strings.Contains(trustListOut, canonicalTarget) {
				t.Fatalf("`wanctl trust servers` = code %d stdout=%q stderr=%q", code, trustListOut, trustListErr)
			}

			// 4. `exec`: stdout propagation + non-zero exit code propagation (subshell in persistent shell + --oneshot).
			wantMsg := fmt.Sprintf("hello-l3-%s", tr)
			execOut, execErr, code := runCLI(t, binPath, ctlEnv, "exec", "--target", devName, fmt.Sprintf("printf 'hello-l3-%%s\\n' %s", tr))
			if code != 0 || strings.TrimRight(execOut, "\r\n") != wantMsg {
				t.Fatalf("`wanctl exec` stdout = code %d stdout=%q stderr=%q; want %q", code, execOut, execErr, wantMsg)
			}
			_, exitErr, code := runCLI(t, binPath, ctlEnv, "exec", "--target", devName, "(exit 42)")
			if code != 42 {
				t.Fatalf("`wanctl exec '(exit 42)'` exit code = %d (stderr=%q), want 42", code, exitErr)
			}
			_, oneshotErr, code := runCLI(t, binPath, ctlEnv, "exec", "--target", devName, "--oneshot", "exit 7")
			if code != 7 {
				t.Fatalf("`wanctl exec --oneshot 'exit 7'` exit code = %d (stderr=%q), want 7", code, oneshotErr)
			}

			// 5. `exec --script`: preserves $, quotes, and multiple lines literally.
			scriptFile := filepath.Join(workDir, "probe.sh")
			scriptSrc := "#!/bin/sh\nVAL='dollar-$VAR-and-\"quotes\"'\nprintf 'script-ok:%s\\n' \"$VAL\"\n"
			if err := os.WriteFile(scriptFile, []byte(scriptSrc), 0o600); err != nil {
				t.Fatal(err)
			}
			scriptOut, scriptErr, code := runCLI(t, binPath, ctlEnv, "exec", "--target", devName, "--script", scriptFile)
			const wantScriptOut = `script-ok:dollar-$VAR-and-"quotes"`
			if code != 0 || strings.TrimRight(scriptOut, "\r\n") != wantScriptOut {
				t.Fatalf("`wanctl exec --script` = code %d stdout=%q stderr=%q; want %q", code, scriptOut, scriptErr, wantScriptOut)
			}

			// 6. `write` / `read` / `edit` (including SHA256 optimistic concurrency).
			remoteText := filepath.Join(workDir, "note.txt")
			initialText := "line1=alpha\nline2=beta\nline3=gamma\n"
			writeOut, writeErr, code := runCLI(t, binPath, ctlEnv, "write", "--target", devName, remoteText, "--content", initialText)
			if code != 0 || !strings.Contains(writeOut, "created") {
				t.Fatalf("`wanctl write` = code %d stdout=%q stderr=%q", code, writeOut, writeErr)
			}

			readOut, readErr, code := runCLI(t, binPath, ctlEnv, "read", "--target", devName, remoteText, "--offset", "1", "--limit", "10")
			if code != 0 || readOut != initialText {
				t.Fatalf("`wanctl read` = code %d stdout=%q stderr=%q", code, readOut, readErr)
			}
			shaMatch := readMetaRe.FindStringSubmatch(readErr)
			if len(shaMatch) != 2 {
				t.Fatalf("`wanctl read` stderr missing expected trailer:\n%s", readErr)
			}
			initialSHA := shaMatch[1]

			editOut, editErr, code := runCLI(t, binPath, ctlEnv, "edit", "--target", devName, remoteText,
				"--old", "line2=beta", "--new", "line2=BETA_UPDATED", "--sha", initialSHA)
			if code != 0 || !strings.Contains(editOut, "replaced 1 occurrence(s)") {
				t.Fatalf("`wanctl edit` = code %d stdout=%q stderr=%q", code, editOut, editErr)
			}

			// Stale SHA must be refused without modifying the file.
			_, staleErr, code := runCLI(t, binPath, ctlEnv, "edit", "--target", devName, remoteText,
				"--old", "line1=alpha", "--new", "line1=SHOULD_NOT_APPLY", "--sha", initialSHA)
			if code == 0 || !strings.Contains(staleErr, "changed since") {
				t.Fatalf("stale-sha edit expected refusal, got code=%d stderr=%q", code, staleErr)
			}

			readOut2, readErr2, code := runCLI(t, binPath, ctlEnv, "read", "--target", devName, remoteText)
			wantEdited := "line1=alpha\nline2=BETA_UPDATED\nline3=gamma\n"
			if code != 0 || readOut2 != wantEdited {
				t.Fatalf("post-edit `wanctl read` = code %d stdout=%q stderr=%q; want %q", code, readOut2, readErr2, wantEdited)
			}

			// 7. `push` / `pull` binary file and verify exact SHA256.
			srcBin := filepath.Join(workDir, "src.bin")
			pushedBin := filepath.Join(workDir, "pushed.bin")
			pulledBin := filepath.Join(workDir, "pulled.bin")
			binData := make([]byte, 64*1024)
			for i := range binData {
				binData[i] = byte((i*37 + i/251) & 0xff)
			}
			wantSum := sha256.Sum256(binData)
			if err := os.WriteFile(srcBin, binData, 0o600); err != nil {
				t.Fatal(err)
			}
			_, pushErr, code := runCLI(t, binPath, ctlEnv, "push", "--target", devName, srcBin, pushedBin)
			if code != 0 {
				t.Fatalf("`wanctl push` = code %d stderr=%q", code, pushErr)
			}
			_, pullErr, code := runCLI(t, binPath, ctlEnv, "pull", "--target", devName, pushedBin, pulledBin)
			if code != 0 {
				t.Fatalf("`wanctl pull` = code %d stderr=%q", code, pullErr)
			}
			pulledData, err := os.ReadFile(pulledBin)
			if err != nil {
				t.Fatalf("read pulled file: %v", err)
			}
			if gotSum := sha256.Sum256(pulledData); gotSum != wantSum || !bytes.Equal(pulledData, binData) {
				t.Fatalf("push/pull SHA256 mismatch: got %x, want %x (len %d vs %d)", gotSum, wantSum, len(pulledData), len(binData))
			}

			// 8. `logs`: remote JSONL activity log records both exec and file events.
			execLogsOut, execLogsErr, code := runCLI(t, binPath, ctlEnv, "logs", "--target", devName, "--type", "exec", "--limit", "50")
			if code != 0 {
				t.Fatalf("`wanctl logs --type exec` = code %d stderr=%q", code, execLogsErr)
			}
			foundExec := false
			foundExit42 := false
			for _, line := range strings.Split(strings.TrimSpace(execLogsOut), "\n") {
				if line == "" {
					continue
				}
				var ev map[string]any
				if err := json.Unmarshal([]byte(line), &ev); err != nil {
					t.Fatalf("invalid JSONL exec log line %q: %v", line, err)
				}
				detail, _ := ev["detail"].(string)
				if strings.Contains(detail, "hello-l3-") && strings.Contains(detail, tr) {
					foundExec = true
				}
				if detail == "(exit 42)" && ev["exit"] == float64(42) {
					foundExit42 = true
				}
			}
			if !foundExec || !foundExit42 {
				t.Fatalf("exec logs missing expected commands (foundExec=%v foundExit42=%v):\n%s", foundExec, foundExit42, execLogsOut)
			}

			fileLogsOut, fileLogsErr, code := runCLI(t, binPath, ctlEnv, "logs", "--target", devName, "--type", "file", "--limit", "50")
			if code != 0 {
				t.Fatalf("`wanctl logs --type file` = code %d stderr=%q", code, fileLogsErr)
			}
			foundFile := false
			for _, line := range strings.Split(strings.TrimSpace(fileLogsOut), "\n") {
				if line == "" {
					continue
				}
				var ev map[string]any
				if err := json.Unmarshal([]byte(line), &ev); err != nil {
					t.Fatalf("invalid JSONL file log line %q: %v", line, err)
				}
				if detail, _ := ev["detail"].(string); strings.Contains(detail, "note.txt") || strings.Contains(detail, "pushed.bin") {
					foundFile = true
				}
			}
			if !foundFile {
				t.Fatalf("file logs missing our file operations:\n%s", fileLogsOut)
			}
		})
	}
}
