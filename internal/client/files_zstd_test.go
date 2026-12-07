package client

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"wanctl/internal/agent"
	"wanctl/internal/eventlog"
	"wanctl/internal/filecodec"
	"wanctl/internal/metrics"
	"wanctl/internal/policy"
	"wanctl/internal/protocol"
	"wanctl/internal/relay"
	"wanctl/internal/transport"

	"github.com/coder/websocket"
)

func TestZstdPushPullRoundTripAndWireSavings(t *testing.T) {
	for _, transportName := range []string{"ws", "http"} {
		t.Run(transportName, func(t *testing.T) {
			srv := httptest.NewServer(relay.New(relay.EnvTokenStore("tok:alice")).Handler())
			defer srv.Close()
			base := srv.URL
			if transportName == "ws" {
				base = "ws" + strings.TrimPrefix(srv.URL, "http")
			}

			t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
			t.Setenv("WANCTL_TELEMETRY", "off")
			ag, err := agent.New(agent.Options{
				RelayURL:  base,
				Token:     "tok",
				Name:      "home-pc",
				AutoYes:   true,
				Transport: transportName,
				Mode:      policy.ModeBypass,
				Version:   "v0.32.0",
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(ag.Close)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go ag.Run(ctx)
			time.Sleep(250 * time.Millisecond)

			cliDir := t.TempDir()
			t.Setenv("WANCTL_CONFIG_DIR", cliDir)
			t.Setenv("WANCTL_RELAY", base)
			t.Setenv("WANCTL_TOKEN", "tok")
			t.Setenv("WANCTL_TRANSPORT", transportName)
			c, err := New()
			if err != nil {
				t.Fatal(err)
			}
			trustServer(t, c, "home-pc")

			workDir := t.TempDir()
			wantPath := metrics.PathRelayWS
			if transportName == "http" {
				wantPath = metrics.PathRelayHTTP
			}

			// 1. Compressible file > 64 KiB (.log) -> compressed both directions.
			compData := bytes.Repeat([]byte(`{"level":"info","service":"wanctl","msg":"zstd streaming payload check"}`+"\n"), 4000)
			compLocal := filepath.Join(workDir, "app.log")
			compRemote := filepath.Join(workDir, "remote.log")
			compBack := filepath.Join(workDir, "back.log")
			if err := os.WriteFile(compLocal, compData, 0o640); err != nil {
				t.Fatal(err)
			}
			if err := c.Push(ctx, "home-pc", compLocal, compRemote); err != nil {
				t.Fatalf("push compressible: %v", err)
			}
			got, err := os.ReadFile(compRemote)
			if err != nil || !bytes.Equal(got, compData) {
				t.Fatalf("pushed compressible mismatch: err=%v len=%d want=%d", err, len(got), len(compData))
			}
			if err := c.Pull(ctx, "home-pc", compRemote, compBack); err != nil {
				t.Fatalf("pull compressible: %v", err)
			}
			got, err = os.ReadFile(compBack)
			if err != nil || !bytes.Equal(got, compData) {
				t.Fatalf("pulled compressible mismatch: err=%v len=%d want=%d", err, len(got), len(compData))
			}

			// 2. Incompressible random file > 64 KiB (.bin) -> raw both directions.
			randData := make([]byte, 200<<10)
			if _, err := rand.Read(randData); err != nil {
				t.Fatal(err)
			}
			randLocal := filepath.Join(workDir, "rand.bin")
			randRemote := filepath.Join(workDir, "remote.bin")
			randBack := filepath.Join(workDir, "back.bin")
			if err := os.WriteFile(randLocal, randData, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := c.Push(ctx, "home-pc", randLocal, randRemote); err != nil {
				t.Fatalf("push random: %v", err)
			}
			if err := c.Pull(ctx, "home-pc", randRemote, randBack); err != nil {
				t.Fatalf("pull random: %v", err)
			}
			got, err = os.ReadFile(randBack)
			if err != nil || !bytes.Equal(got, randData) {
				t.Fatalf("pulled random mismatch: err=%v len=%d want=%d", err, len(got), len(randData))
			}

			// 3. Pre-compressed extension (.png) with repetitive bytes -> skipped (raw).
			pngData := bytes.Repeat([]byte{0x00, 0x01, 0x02, 0x03}, 50<<10)
			pngLocal := filepath.Join(workDir, "img.png")
			pngRemote := filepath.Join(workDir, "remote.png")
			pngBack := filepath.Join(workDir, "back.png")
			if err := os.WriteFile(pngLocal, pngData, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := c.Push(ctx, "home-pc", pngLocal, pngRemote); err != nil {
				t.Fatalf("push png: %v", err)
			}
			if err := c.Pull(ctx, "home-pc", pngRemote, pngBack); err != nil {
				t.Fatalf("pull png: %v", err)
			}
			got, err = os.ReadFile(pngBack)
			if err != nil || !bytes.Equal(got, pngData) {
				t.Fatalf("pulled png mismatch: err=%v len=%d want=%d", err, len(got), len(pngData))
			}

			// 4. Medium file (4096 <= size <= 64 KiB) -> Push stays pipelined raw, Pull compresses.
			medData := bytes.Repeat([]byte("small-pipelined-text-"), 500)
			medLocal := filepath.Join(workDir, "med.txt")
			medRemote := filepath.Join(workDir, "remote-med.txt")
			medBack := filepath.Join(workDir, "back-med.txt")
			if err := os.WriteFile(medLocal, medData, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := c.Push(ctx, "home-pc", medLocal, medRemote); err != nil {
				t.Fatalf("push med: %v", err)
			}
			if err := c.Pull(ctx, "home-pc", medRemote, medBack); err != nil {
				t.Fatalf("pull med: %v", err)
			}
			got, err = os.ReadFile(medBack)
			if err != nil || !bytes.Equal(got, medData) {
				t.Fatalf("pulled med mismatch: err=%v len=%d want=%d", err, len(got), len(medData))
			}

			// 5. Tiny file (< 4096 bytes) -> uncompressed both directions.
			tinyData := bytes.Repeat([]byte("tiny"), 500) // 2000 bytes
			tinyLocal := filepath.Join(workDir, "tiny.txt")
			tinyRemote := filepath.Join(workDir, "remote-tiny.txt")
			tinyBack := filepath.Join(workDir, "back-tiny.txt")
			if err := os.WriteFile(tinyLocal, tinyData, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := c.Push(ctx, "home-pc", tinyLocal, tinyRemote); err != nil {
				t.Fatalf("push tiny: %v", err)
			}
			if err := c.Pull(ctx, "home-pc", tinyRemote, tinyBack); err != nil {
				t.Fatalf("pull tiny: %v", err)
			}
			got, err = os.ReadFile(tinyBack)
			if err != nil || !bytes.Equal(got, tinyData) {
				t.Fatalf("pulled tiny mismatch: err=%v len=%d want=%d", err, len(got), len(tinyData))
			}

			store, err := eventlog.OpenMetrics()
			if err != nil {
				t.Fatal(err)
			}
			events, err := store.ReadMetrics(time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			var transfers []metrics.TransferEvent
			for _, ev := range events {
				if ev.Group == metrics.GroupTransfer && ev.Transfer != nil {
					if err := metrics.ValidateEvent(ev); err != nil {
						t.Fatalf("invalid transfer event: %v", err)
					}
					transfers = append(transfers, *ev.Transfer)
				}
			}
			if len(transfers) != 10 {
				t.Fatalf("got %d transfer events, want 10: %+v", len(transfers), transfers)
			}
			for i, tr := range transfers {
				if tr.Path != wantPath {
					t.Fatalf("transfer[%d].Path = %q, want %q", i, tr.Path, wantPath)
				}
			}
			// 0..1: compressible > 64 KiB push & pull -> both compressed.
			for i, wantDir := range []string{metrics.DirUp, metrics.DirDown} {
				tr := transfers[i]
				if tr.Dir != wantDir || !tr.Compressed || tr.BytesRaw != int64(len(compData)) || tr.BytesWire <= 0 || tr.BytesWire >= tr.BytesRaw/2 {
					t.Fatalf("transfer[%d] = %+v, want dir=%s compressed wire << raw(%d)", i, tr, wantDir, len(compData))
				}
			}
			// 2..5: random & .png -> all uncompressed.
			for i := 2; i < 6; i++ {
				tr := transfers[i]
				if tr.Compressed || tr.BytesWire != tr.BytesRaw {
					t.Fatalf("transfer[%d] = %+v, want uncompressed BytesWire == BytesRaw", i, tr)
				}
			}
			// 6: med push (<= 64 KiB) -> pipelined raw.
			if transfers[6].Dir != metrics.DirUp || transfers[6].Compressed || transfers[6].BytesWire != transfers[6].BytesRaw {
				t.Fatalf("transfer[6] = %+v, want uncompressed pipelined push", transfers[6])
			}
			// 7: med pull (>= 4096) -> zstd compressed.
			if transfers[7].Dir != metrics.DirDown || !transfers[7].Compressed || transfers[7].BytesWire >= transfers[7].BytesRaw {
				t.Fatalf("transfer[7] = %+v, want compressed pull", transfers[7])
			}
			// 8..9: tiny (< 4096) push & pull -> both uncompressed.
			for i := 8; i < 10; i++ {
				tr := transfers[i]
				if tr.Compressed || tr.BytesWire != tr.BytesRaw {
					t.Fatalf("transfer[%d] = %+v, want uncompressed tiny transfer", i, tr)
				}
			}
		})
	}
}

func TestPushOverFallsBackToRawForOldAgent(t *testing.T) {
	cConn, sConn := net.Pipe()
	defer cConn.Close()
	defer sConn.Close()

	payload := bytes.Repeat([]byte("backward-compatible-old-agent-line\n"), 4000)
	gotCh := make(chan []byte, 1)
	errCh := make(chan error, 1)

	go func() {
		req, err := protocol.ReadMessage(sConn)
		if err != nil {
			errCh <- err
			return
		}
		if req.Kind != protocol.KindFilePut || len(req.Accept) == 0 || req.Accept[0] != filecodec.EncodingZstd {
			errCh <- os.ErrInvalid
			return
		}
		// Simulate an old agent ignoring Accept and replying KindOK without Encoding.
		if err := protocol.WriteMessage(sConn, protocol.Message{Kind: protocol.KindOK}); err != nil {
			errCh <- err
			return
		}
		var raw bytes.Buffer
		for {
			ft, p, err := protocol.ReadFrame(sConn)
			if err != nil {
				errCh <- err
				return
			}
			if ft == protocol.FrameData {
				raw.Write(p)
				continue
			}
			if ft == protocol.FrameJSON {
				m, err := protocol.DecodeMessage(p)
				if err != nil || m.Kind != protocol.KindEOF {
					errCh <- os.ErrInvalid
					return
				}
				break
			}
		}
		if err := protocol.WriteMessage(sConn, protocol.Message{Kind: protocol.KindOK, Size: int64(raw.Len())}); err != nil {
			errCh <- err
			return
		}
		gotCh <- raw.Bytes()
		errCh <- nil
	}()

	wire, compressed, err := pushOver(cConn, "remote.txt", bytes.NewReader(payload), int64(len(payload)), 0o644)
	if err != nil {
		t.Fatalf("pushOver: %v", err)
	}
	if compressed || wire != int64(len(payload)) {
		t.Fatalf("compressed=%v wire=%d, want false and %d", compressed, wire, len(payload))
	}
	if serr := <-errCh; serr != nil {
		t.Fatalf("old agent mock: %v", serr)
	}
	if got := <-gotCh; !bytes.Equal(got, payload) {
		t.Fatalf("old agent received %d bytes, want %d raw", len(got), len(payload))
	}
}

func TestOldClientWithoutAcceptWorksAgainstNewAgent(t *testing.T) {
	srv := httptest.NewServer(relay.New(relay.EnvTokenStore("tok:alice")).Handler())
	defer srv.Close()
	base := "ws" + strings.TrimPrefix(srv.URL, "http")

	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_TELEMETRY", "off")
	ag, err := agent.New(agent.Options{
		RelayURL:  base,
		Token:     "tok",
		Name:      "home-pc",
		AutoYes:   true,
		Transport: "ws",
		Mode:      policy.ModeBypass,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ag.Close)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ag.Run(ctx)
	time.Sleep(200 * time.Millisecond)

	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_RELAY", base)
	t.Setenv("WANCTL_TOKEN", "tok")
	t.Setenv("WANCTL_TRANSPORT", "ws")
	c, err := New()
	if err != nil {
		t.Fatal(err)
	}
	trustServer(t, c, "home-pc")

	payload := bytes.Repeat([]byte("legacy-client-no-accept-line\n"), 4000)
	remotePath := filepath.Join(t.TempDir(), "legacy.txt")

	// Old-client Push (no Accept field in KindFilePut).
	conn, err := c.connect(ctx, "home-pc")
	if err != nil {
		t.Fatal(err)
	}
	if err := protocol.WriteMessage(conn, protocol.Message{
		Kind: protocol.KindFilePut, Path: remotePath, Size: int64(len(payload)), Mode: 0o644,
	}); err != nil {
		t.Fatal(err)
	}
	okMsg, err := readReply(conn, protocol.KindOK, "put")
	if err != nil {
		t.Fatal(err)
	}
	if okMsg.Encoding != "" {
		t.Fatalf("expected empty Encoding for old client, got %q", okMsg.Encoding)
	}
	if err := protocol.WriteFrame(conn, protocol.FrameData, payload); err != nil {
		t.Fatal(err)
	}
	if err := protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindEOF}); err != nil {
		t.Fatal(err)
	}
	done, err := protocol.ReadMessage(conn)
	conn.Close()
	if err != nil || done.Kind != protocol.KindOK || done.Size != int64(len(payload)) {
		t.Fatalf("legacy put done=%+v err=%v", done, err)
	}

	// Old-client Pull (no Accept field in KindFileGet).
	conn2, err := c.connect(ctx, "home-pc")
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	if err := protocol.WriteMessage(conn2, protocol.Message{Kind: protocol.KindFileGet, Path: remotePath}); err != nil {
		t.Fatal(err)
	}
	meta, err := readReply(conn2, protocol.KindFileMeta, "get")
	if err != nil {
		t.Fatal(err)
	}
	if meta.Encoding != "" {
		t.Fatalf("expected empty Encoding for old client pull, got %q", meta.Encoding)
	}
	var got bytes.Buffer
	for {
		ft, p, err := protocol.ReadFrame(conn2)
		if err != nil {
			t.Fatal(err)
		}
		if ft == protocol.FrameData {
			got.Write(p)
			continue
		}
		if ft == protocol.FrameJSON {
			m, _ := protocol.DecodeMessage(p)
			if m.Kind == protocol.KindEOF {
				break
			}
			t.Fatalf("unexpected frame msg: %+v", m)
		}
	}
	if !bytes.Equal(got.Bytes(), payload) {
		t.Fatalf("legacy pull mismatch: got %d want %d", got.Len(), len(payload))
	}
}

func TestZstdSecurityAndCorruptionGuardsOnPush(t *testing.T) {
	srv := httptest.NewServer(relay.New(relay.EnvTokenStore("tok:alice")).Handler())
	defer srv.Close()
	base := "ws" + strings.TrimPrefix(srv.URL, "http")

	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_TELEMETRY", "off")
	ag, err := agent.New(agent.Options{
		RelayURL:  base,
		Token:     "tok",
		Name:      "home-pc",
		AutoYes:   true,
		Transport: "ws",
		Mode:      policy.ModeBypass,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ag.Close)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ag.Run(ctx)
	time.Sleep(200 * time.Millisecond)

	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_RELAY", base)
	t.Setenv("WANCTL_TOKEN", "tok")
	t.Setenv("WANCTL_TRANSPORT", "ws")
	c, err := New()
	if err != nil {
		t.Fatal(err)
	}
	trustServer(t, c, "home-pc")

	compressBytes := func(raw []byte) []byte {
		var buf bytes.Buffer
		enc, err := filecodec.NewEncoder(&buf)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := enc.Write(raw); err != nil {
			t.Fatal(err)
		}
		if err := enc.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}

	sendMalformedPut := func(name string, declaredSize int64, wireChunks ...[]byte) error {
		conn, err := c.connect(ctx, "home-pc")
		if err != nil {
			return err
		}
		defer conn.Close()
		targetFile := filepath.Join(t.TempDir(), name)
		if err := protocol.WriteMessage(conn, protocol.Message{
			Kind:   protocol.KindFilePut,
			Path:   targetFile,
			Size:   declaredSize,
			Mode:   0o644,
			Accept: []string{filecodec.EncodingZstd},
		}); err != nil {
			return err
		}
		reply, err := readReply(conn, protocol.KindOK, "put")
		if err != nil || reply.Encoding != filecodec.EncodingZstd {
			t.Fatalf("%s: unexpected put reply=%+v err=%v", name, reply, err)
		}
		for _, ch := range wireChunks {
			if err := protocol.WriteFrame(conn, protocol.FrameData, ch); err != nil {
				break
			}
		}
		_ = protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindEOF})
		done, err := protocol.ReadMessage(conn)
		if err != nil {
			return err
		}
		if done.Kind == protocol.KindError {
			return &remoteProtocolError{msg: done.Reason}
		}
		if _, statErr := os.Stat(targetFile); statErr == nil {
			t.Fatalf("%s: file %s should not have been committed", name, targetFile)
		}
		return nil
	}

	// 1. Zip-bomb: declared size 100 bytes, zstd expands to 10 KiB.
	bombWire := compressBytes(bytes.Repeat([]byte("B"), 10<<10))
	if err := sendMalformedPut("zipbomb.txt", 100, bombWire); err == nil {
		t.Fatal("zip-bomb upload unexpectedly succeeded")
	}

	// 2. Truncated zstd stream: valid 4 KiB payload cut in half.
	fullWire := compressBytes(bytes.Repeat([]byte("T"), 4096))
	if err := sendMalformedPut("truncated.txt", 4096, fullWire[:len(fullWire)/2]); err == nil {
		t.Fatal("truncated zstd upload unexpectedly succeeded")
	}

	// 3. Trailing garbage in separate FrameData after valid zstd stream.
	if err := sendMalformedPut("trailing.txt", 4096, fullWire, []byte("GARBAGE")); err == nil {
		t.Fatal("trailing-garbage zstd upload unexpectedly succeeded")
	}
}

func TestZstdSecurityAndCompatibilityOnPull(t *testing.T) {
	// Spin up a local WS+TLS mock agent server behind a test relay-style WS dialer
	// by using real transport.ServerHandshake on a minimal WS endpoint.
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	agentID, err := transport.LoadOrCreateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	clientID, err := transport.LoadOrCreateIdentity()
	if err != nil {
		t.Fatal(err)
	}

	var mode atomic.Int32 // 0=old raw, 1=zip-bomb, 2=truncated, 3=trailing-garbage
	compressBytes := func(raw []byte) []byte {
		var buf bytes.Buffer
		enc, _ := filecodec.NewEncoder(&buf)
		_, _ = enc.Write(raw)
		_ = enc.Close()
		return buf.Bytes()
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/resolve":
			_ = json.NewEncoder(w).Encode(map[string]string{"target": "alice/mock-box"})
		case "/dial":
			wsc, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			nc := websocket.NetConn(r.Context(), wsc, websocket.MessageBinary)
			defer nc.Close()
			tlsConn, fp, err := transport.ServerHandshake(r.Context(), nc, agentID)
			if err != nil || fp != clientID.Fingerprint {
				return
			}
			defer tlsConn.Close()
			hello, err := protocol.ReadMessage(tlsConn)
			if err != nil || hello.Kind != protocol.KindHello {
				return
			}
			if err := protocol.WriteMessage(tlsConn, protocol.Message{Kind: protocol.KindOK}); err != nil {
				return
			}
			getReq, err := protocol.ReadMessage(tlsConn)
			if err != nil || getReq.Kind != protocol.KindFileGet {
				return
			}
			switch mode.Load() {
			case 0: // old agent: omits Encoding, sends raw
				_ = protocol.WriteMessage(tlsConn, protocol.Message{Kind: protocol.KindFileMeta, Size: 11, Mode: 0o644})
				_ = protocol.WriteFrame(tlsConn, protocol.FrameData, []byte("hello-world"))
				_ = protocol.WriteMessage(tlsConn, protocol.Message{Kind: protocol.KindEOF})
			case 1: // zip-bomb: claims Size=64, streams 10 KiB compressed
				_ = protocol.WriteMessage(tlsConn, protocol.Message{Kind: protocol.KindFileMeta, Size: 64, Mode: 0o644, Encoding: filecodec.EncodingZstd})
				_ = protocol.WriteFrame(tlsConn, protocol.FrameData, compressBytes(bytes.Repeat([]byte("Z"), 10<<10)))
				_ = protocol.WriteMessage(tlsConn, protocol.Message{Kind: protocol.KindEOF})
			case 2: // truncated zstd stream
				_ = protocol.WriteMessage(tlsConn, protocol.Message{Kind: protocol.KindFileMeta, Size: 4096, Mode: 0o644, Encoding: filecodec.EncodingZstd})
				wire := compressBytes(bytes.Repeat([]byte("T"), 4096))
				_ = protocol.WriteFrame(tlsConn, protocol.FrameData, wire[:len(wire)/2])
				_ = protocol.WriteMessage(tlsConn, protocol.Message{Kind: protocol.KindEOF})
			case 3: // trailing garbage after valid zstd stream
				_ = protocol.WriteMessage(tlsConn, protocol.Message{Kind: protocol.KindFileMeta, Size: 4096, Mode: 0o644, Encoding: filecodec.EncodingZstd})
				wire := compressBytes(bytes.Repeat([]byte("G"), 4096))
				_ = protocol.WriteFrame(tlsConn, protocol.FrameData, wire)
				_ = protocol.WriteFrame(tlsConn, protocol.FrameData, []byte("TRAILING"))
				_ = protocol.WriteMessage(tlsConn, protocol.Message{Kind: protocol.KindEOF})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("WANCTL_TELEMETRY", "off")
	knownServers := transport.NewMemStore()
	if err := knownServers.Pin("alice/mock-box", agentID.Fingerprint, false); err != nil {
		t.Fatal(err)
	}
	c := NewWith(clientID, knownServers, "ws"+strings.TrimPrefix(srv.URL, "http"), "tok", "ws")

	ctx := context.Background()
	local := filepath.Join(t.TempDir(), "out.txt")

	// Mode 0: old agent raw pull works and creates local file.
	mode.Store(0)
	if err := c.Pull(ctx, "alice/mock-box", "/remote.txt", local); err != nil {
		t.Fatalf("old-agent Pull failed: %v", err)
	}
	if got, _ := os.ReadFile(local); string(got) != "hello-world" {
		t.Fatalf("old-agent Pull = %q, want hello-world", got)
	}

	// Modes 1..3: malicious/corrupted zstd streams MUST fail and MUST NOT clobber existing local file.
	for _, tc := range []struct {
		name string
		m    int32
	}{
		{"zip-bomb", 1},
		{"truncated", 2},
		{"trailing-garbage", 3},
	} {
		mode.Store(tc.m)
		if err := c.Pull(ctx, "alice/mock-box", "/remote.txt", local); err == nil {
			t.Fatalf("%s Pull unexpectedly succeeded", tc.name)
		}
		if got, _ := os.ReadFile(local); string(got) != "hello-world" {
			t.Fatalf("%s Pull clobbered existing local file: got %q", tc.name, got)
		}
	}
}

func TestTransferTelemetryUploadGating(t *testing.T) {
	var ingestCount atomic.Int32
	var ingestedEvents []metrics.Event
	inner := relay.New(relay.EnvTokenStore("tok:alice")).Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/u/telemetry-pref":
			if r.Method == http.MethodGet {
				_ = json.NewEncoder(w).Encode(map[string]any{"enabled": true, "updated_at": time.Now().UTC()})
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/metrics/ingest":
			ingestCount.Add(1)
			var body metricsIngestRequest
			if err := json.NewDecoder(r.Body).Decode(&body); err == nil {
				ingestedEvents = append(ingestedEvents, body.Events...)
			}
			w.WriteHeader(http.StatusOK)
		default:
			inner.ServeHTTP(w, r)
		}
	}))
	defer srv.Close()
	base := "ws" + strings.TrimPrefix(srv.URL, "http")

	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_TELEMETRY", "off")
	ag, err := agent.New(agent.Options{
		RelayURL:  base,
		Token:     "tok",
		Name:      "home-pc",
		AutoYes:   true,
		Transport: "ws",
		Mode:      policy.ModeBypass,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ag.Close)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ag.Run(ctx)
	time.Sleep(200 * time.Millisecond)

	cliDir := t.TempDir()
	t.Setenv("WANCTL_CONFIG_DIR", cliDir)
	t.Setenv("WANCTL_RELAY", base)
	t.Setenv("WANCTL_TOKEN", "tok")
	t.Setenv("WANCTL_TRANSPORT", "ws")
	c, err := New()
	if err != nil {
		t.Fatal(err)
	}
	trustServer(t, c, "home-pc")

	// With WANCTL_TELEMETRY=off, Push writes locally and sends zero /metrics/ingest requests.
	data := bytes.Repeat([]byte("telemetry-gating-zstd-payload\n"), 3000)
	local := filepath.Join(t.TempDir(), "data.txt")
	remote := filepath.Join(t.TempDir(), "remote.txt")
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := c.Push(ctx, "home-pc", local, remote); err != nil {
		t.Fatalf("push off: %v", err)
	}
	if ingestCount.Load() != 0 {
		t.Fatalf("ingestCount = %d with WANCTL_TELEMETRY=off, want 0", ingestCount.Load())
	}

	// With WANCTL_TELEMETRY=on, Pull uploads local backlog + new transfer event.
	t.Setenv("WANCTL_TELEMETRY", "on")
	back := filepath.Join(t.TempDir(), "back.txt")
	if err := c.Pull(ctx, "home-pc", remote, back); err != nil {
		t.Fatalf("pull on: %v", err)
	}
	if ingestCount.Load() == 0 {
		t.Fatal("expected /metrics/ingest upload when WANCTL_TELEMETRY=on")
	}
	var sawUp, sawDown bool
	for _, ev := range ingestedEvents {
		if ev.Group == metrics.GroupTransfer && ev.Transfer != nil {
			if ev.Transfer.Dir == metrics.DirUp && ev.Transfer.Compressed && ev.Transfer.BytesWire < ev.Transfer.BytesRaw {
				sawUp = true
			}
			if ev.Transfer.Dir == metrics.DirDown && ev.Transfer.Compressed && ev.Transfer.BytesWire < ev.Transfer.BytesRaw {
				sawDown = true
			}
		}
	}
	if !sawUp || !sawDown {
		t.Fatalf("ingested transfer events missing up(%v) or down(%v): %+v", sawUp, sawDown, ingestedEvents)
	}
}
