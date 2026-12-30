// A minimal native v1 peer for host integration tests. It intentionally
// shares no host implementation or test runtime with the caller.
package main

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"os"
)

func frame() (byte, []byte) {
	var h [5]byte
	if _, err := io.ReadFull(os.Stdin, h[:]); err != nil {
		os.Exit(0)
	}
	n := binary.BigEndian.Uint32(h[1:])
	if n == 0 || n > 256<<10 {
		os.Exit(2)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(os.Stdin, b); err != nil {
		os.Exit(2)
	}
	return h[0], b
}

func send(kind byte, b []byte) {
	h := binary.BigEndian.AppendUint32([]byte{kind}, uint32(len(b)))
	if _, err := os.Stdout.Write(append(h, b...)); err != nil {
		os.Exit(3)
	}
}

func main() {
	if len(os.Args) != 1 || os.Getenv("WANCTL_TOKEN") != "" || os.Getenv("PATH") != "" {
		os.Exit(4)
	}
	kind, data := frame()
	var hello struct {
		Op       string
		Display  string
		SID      uint32
		Versions []int
		ID       string
		HostAPI  int `json:"host_api"`
	}
	if kind != 1 || json.Unmarshal(data, &hello) != nil || hello.Op != "ext_hello" || hello.SID != 0 ||
		len(hello.Versions) != 1 || hello.Versions[0] != 1 || hello.ID != "remote-desktop" || hello.HostAPI != 1 {
		os.Exit(5)
	}
	if hello.Display == "control" {
		control()
		return
	}
	// Always report our actual identity, including when the host expects a
	// different version. A mismatch must fail during negotiation.
	send(1, []byte(`{"op":"ext_ok","sid":0,"ext_version":1,"host_api":1,"id":"remote-desktop","version":"1.0.0"}`))
	kind, data = frame()
	var open struct {
		V, SID, Credit               uint32
		Op, Plugin, Method, Resource string
		RequestID                    string `json:"request_id"`
	}
	if kind != 1 || json.Unmarshal(data, &open) != nil || open.Op != "open" || open.V != 1 || open.SID != 1 ||
		open.RequestID != "0123456789abcdef0123456789abcdef" || open.Credit < 32 || open.Plugin != "remote-desktop" || open.Method != "view" || open.Resource != "synthetic" {
		os.Exit(6)
	}
	send(1, []byte(`{"v":1,"sid":1,"op":"accepted","credit":32}`))
	kind, data = frame()
	if kind != 5 || len(data) <= 12 || len(data) > 44 || binary.BigEndian.Uint32(data) != 1 || binary.BigEndian.Uint64(data[4:]) != 1 {
		os.Exit(7)
	}
	send(5, data)
	kind, data = frame()
	var end struct {
		Op  string
		SID uint32
	}
	if kind != 1 || json.Unmarshal(data, &end) != nil || end.SID != 1 || end.Op != "fin" {
		return
	}
	send(1, []byte(`{"v":1,"sid":1,"op":"fin"}`))
	// Wait for the host to close the dedicated connection.
	_, _ = io.Copy(io.Discard, os.Stdin)
}

// A signed test writer, without an OS adapter. Exercise the two independent
// ways the host can learn about a failed cleanup, even after a local abort.
func control() {
	send(1, []byte(`{"op":"ext_ok","sid":0,"ext_version":1,"host_api":1,"id":"remote-desktop","version":"1.0.0","display_capture":"h264","physical_monitor":"active"}`))
	kind, b := frame()
	var req struct{ Op, Method string }
	if kind != 1 || json.Unmarshal(b, &req) != nil || req.Op != "open" || req.Method != "control" {
		os.Exit(6)
	}
	send(1, []byte(`{"v":1,"sid":1,"op":"accepted","credit":32}`))
	kind, b = frame()
	var abort struct{ Op, Code string }
	if kind != 1 || json.Unmarshal(b, &abort) != nil {
		os.Exit(7)
	}
	switch {
	case abort.Op == "cancel" || abort.Code == "failed":
		send(1, []byte(`{"v":1,"sid":1,"op":"reset","code":"failed"}`))
		// Even a zero exit must not erase a reported failure.
	case abort.Code == "revoked":
		os.Exit(1)
	case abort.Code == "cancelled":
		os.Exit(20)
	default:
		send(1, []byte(`{"v":1,"sid":1,"op":"close"}`))
	}
}
