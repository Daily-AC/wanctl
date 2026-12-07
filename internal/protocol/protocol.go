// Package protocol defines the wire format spoken between the lanctl client and
// server over a TLS connection.
//
// The framing is deliberately tiny: every frame is
//
//	[1 byte type][4 byte big-endian length][length bytes payload]
//
// Control messages (handshake, exec request, exit status, errors) are JSON and
// travel in FrameJSON frames. Bulk bytes (command output, file contents) travel
// in FrameStdout / FrameStderr / FrameData frames with a raw payload so we don't
// pay a base64 tax on every chunk of output.
package protocol

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// FrameType identifies what a frame carries.
type FrameType byte

const (
	FrameJSON   FrameType = 1 // a control Message, JSON-encoded
	FrameStdout FrameType = 2 // raw stdout bytes from a command
	FrameStderr FrameType = 3 // raw stderr bytes from a command
	FrameData   FrameType = 5 // raw file content bytes
)

// MaxFrame caps a single frame payload (16 MiB) to bound memory per read.
const MaxFrame = 16 << 20

// MaxFileSize is the largest file accepted by one upload (1 GiB).
const MaxFileSize int64 = 1 << 30

// Message kinds for FrameJSON control frames.
const (
	KindHello     = "hello"      // client -> server, opening greeting
	KindExec      = "exec"       // client -> server, run a command
	KindCancel    = "cancel"     // client -> server, abort the command running on this stream
	KindExecAsync = "exec_async" // client -> server, start a background job, return its id
	KindExecPoll  = "exec_poll"  // client -> server, fetch a background job's new output + status
	KindExit      = "exit"       // server -> client, command finished
	KindError     = "error"      // either direction, fatal request error
	KindReject    = "reject"     // server -> client, pairing/authz denied
	KindOK        = "ok"         // generic acknowledgement
	KindFilePut   = "file_put"   // client -> server, begin upload
	KindFileGet   = "file_get"   // client -> server, request download
	KindFileMeta  = "file_meta"  // server -> client, download metadata

	// Native file inspection and patching. file_get/file_put move whole files
	// and file_read/file_edit address their contents: a line range out, a
	// string replacement in. Both are implemented in Go on the device, so they
	// behave the same on Linux, macOS, Windows and Android instead of inheriting
	// whatever cat/sed/echo do in that device's shell.
	KindFileRead   = "file_read"   // client -> server, read a line range
	KindFileEdit   = "file_edit"   // client -> server, replace a string in place
	KindFileWrite  = "file_write"  // client -> server, create or overwrite a text file
	KindFileResult = "file_result" // server -> client, result of a read, an edit or a write

	KindEOF    = "eof"    // end of a FrameData stream
	KindLogs   = "logs"   // client -> server, request event-log lines
	KindStatus = "status" // client -> server, request read-only agent status

	// console session (portal <-> device control plane)
	KindPackageInstall  = "package_install"  // portal -> device: Package + Version only
	KindInstallProgress = "install_progress" // device -> portal, unsolicited
	KindConsoleHello    = "console_hello"    // portal -> device, opens a control-plane session
	KindConsoleState    = "console_state"    // both: request state / device replies with Data
	KindDecide          = "decide"           // portal -> device, resolve a pending approval
	KindRuleAdd         = "rule_add"         // portal -> device, add an allow-list rule
	KindRuleRm          = "rule_rm"          // portal -> device, remove rule by Index
	KindModeSet         = "mode_set"         // portal -> device, set normal/bypass
	KindApprovalNotif   = "approval_notif"   // device -> portal, UNSOLICITED: pending set changed
	KindPairDecide      = "pair_decide"      // portal -> device, trust/deny a pending controller pairing
	KindTrustRevoke     = "trust_revoke"     // portal -> device, drop a trusted controller by fingerprint
	KindADBPair         = "adb_pair"         // console administrator pairs this Android installation with local adbd
	KindTimeoutSet      = "timeout_set"      // portal -> device, set how long an approval waits (TimeoutSec; 0 = default)
	KindApprovalPush    = "approval_push"    // portal -> approval phone, show or update an approval card (Data: ApprovalCard)
	KindApprovalReply   = "approval_reply"   // approval phone -> portal, UNSOLICITED: the owner's decision (ApprovalID, Verdict)
	KindGrantOnce       = "grant_once"       // portal -> device, allow one matching request within TimeoutSec (late approval)

	// LAN direct ticket handshake (controller -> agent after mTLS on ephemeral LAN listener)
	KindLANTicket = "lan_ticket"
)

// Message is the JSON body of a FrameJSON frame. Fields are reused across kinds;
// only those relevant to a given Kind are populated.
type Message struct {
	Desktop        *DesktopRequest  `json:"desktop,omitempty"`
	DesktopResult  *DesktopResult   `json:"desktop_result,omitempty"`
	Kind           string           `json:"kind"`
	Action         string           `json:"action,omitempty"`
	WorkspaceID    string           `json:"workspace_id,omitempty"`
	RequestID      string           `json:"request_id,omitempty"`
	Workspace      *WorkspaceResult `json:"workspace,omitempty"`
	Script         string           `json:"script,omitempty"`
	Interp         string           `json:"interp,omitempty"`
	WaitMillis     int              `json:"wait_ms,omitempty"`
	WorkspaceReuse bool             `json:"workspace_reuse,omitempty"`

	// hello
	Role    string `json:"role,omitempty"`
	Name    string `json:"name,omitempty"`
	Label   string `json:"label,omitempty"` // controller self-description shown at pairing/audit
	Version string `json:"version,omitempty"`
	Package string `json:"package,omitempty"`

	// exec
	Command string `json:"command,omitempty"`
	OneShot bool   `json:"oneshot,omitempty"`
	Cwd     string `json:"cwd,omitempty"` // working directory for the command (policy scope)

	// exec output spill-to-file fields (0 = disabled; SpillKept < Size when capped)
	SpillAfter int64 `json:"spill_after,omitempty"`
	SpillKept  int64 `json:"spill_kept,omitempty"`

	// exec elevation (Android; omitted unless elevating; ElevatedVia echoed on exit)
	Elevate     bool   `json:"elevate,omitempty"`
	Via         string `json:"via,omitempty"`
	ElevatedVia string `json:"elevated_via,omitempty"`

	// exit
	Code int `json:"code,omitempty"`

	// exec_async / exec_poll (background jobs)
	JobID   string `json:"job_id,omitempty"`  // server->client on start; client->server on poll
	Offset  int64  `json:"offset,omitempty"`  // poll: bytes already consumed (req) / new total length (resp)
	Running bool   `json:"running,omitempty"` // poll resp: true = job still running (Code not yet meaningful)

	// error / reject
	Reason     string `json:"reason,omitempty"`
	PairingURL string `json:"pairing_url,omitempty"` // reject: portal URL for retroactive TOFU pairing

	// file_put / file_get / file_meta / ok (or spill file on exit)
	Path     string   `json:"path,omitempty"`
	Size     int64    `json:"size,omitempty"`
	Mode     uint32   `json:"mode,omitempty"` // file permission bits
	Encoding string   `json:"encoding,omitempty"`
	Accept   []string `json:"accept,omitempty"`
	Caps     []string `json:"caps,omitempty"`

	// file_read reuses Path, Offset (1-based line), Limit (max lines).
	Old         string      `json:"old,omitempty"`             // edit: text to find; never empty
	New         string      `json:"new,omitempty"`             // edit: replacement; empty deletes
	All         bool        `json:"all,omitempty"`             // edit: replace all occurrences
	ExpectedSHA string      `json:"expected_sha256,omitempty"` // edit: optimistic concurrency hash
	Content     string      `json:"content,omitempty"`         // write: full file text
	Edits       []FileEdit  `json:"edits,omitempty"`           // atomic multi-edit (exclusive with Old/New)
	File        *FileResult `json:"file,omitempty"`            // file_read/file_edit result (also populated on refusal)

	// logs
	LogType string `json:"log_type,omitempty"`
	Grep    string `json:"grep,omitempty"`
	Since   string `json:"since,omitempty"` // RFC3339
	Limit   int    `json:"limit,omitempty"`

	// console session control plane
	Verdict     string          `json:"verdict,omitempty"`      // decide: y/a/g/n
	ApprovalID  string          `json:"approval_id,omitempty"`  // decide: which pending
	Approver    string          `json:"approver,omitempty"`     // decide: "portal:<email>" for audit
	ConsoleMode string          `json:"console_mode,omitempty"` // mode_set: normal/bypass
	RuleKind    string          `json:"rule_kind,omitempty"`    // rule_add: exec/read/write
	Pattern     string          `json:"pattern,omitempty"`      // rule_add: command or dir
	Dir         string          `json:"dir,omitempty"`          // rule_add: exec dir scope
	Scope       string          `json:"scope,omitempty"`        // rule_add: dir/global
	Index       int             `json:"index,omitempty"`        // rule_rm
	TimeoutSec  int             `json:"timeout_sec,omitempty"`  // timeout_set: approval wait in seconds (0 = restore default)
	PairPort    int             `json:"pair_port,omitempty"`
	PairCode    string          `json:"pair_code,omitempty"`
	FP          string          `json:"fp,omitempty"` // pair_decide: controller fingerprint
	LANTicket   string          `json:"lan_ticket,omitempty"`
	Data        json.RawMessage `json:"data,omitempty"` // console_state / approval_notif payload
}

// FileEdit is one replacement inside a multi-edit file_edit request.
type FileEdit struct {
	Old string `json:"old"` // the text to find; must occur exactly once in the original
	New string `json:"new"` // what to put there; empty deletes Old
}

// File operation limits.
const (
	MaxReadBytes     = 256 << 10 // max returned bytes per file_read
	MaxEditBytes     = 8 << 20   // max file size rewritten by file_edit
	DefaultReadLines = 2000
	MaxBatchEdits    = 64 // bounds O(edits * fileSize) CPU per request
)

// FileResult is what a device reports after a file_read or a file_edit.
type FileResult struct {
	// read
	Content    string `json:"content,omitempty"`     // the requested lines, line endings as stored
	TotalLines int    `json:"total_lines,omitempty"` // lines in the whole file
	FirstLine  int    `json:"first_line,omitempty"`  // 1-based number of the first returned line
	LastLine   int    `json:"last_line,omitempty"`   // 1-based number of the last returned line
	Truncated  bool   `json:"truncated,omitempty"`   // the byte cap cut the requested range short
	// LongLine names a line that does not fit in MaxReadBytes on its own, whose
	// first MaxReadBytes are returned as a prefix. It is the one case where
	// asking again from the next line would not make progress, so every surface
	// tells the caller to reach for a different tool instead of paging on.
	LongLine int `json:"long_line,omitempty"`

	// edit
	Replaced    int `json:"replaced,omitempty"`    // occurrences actually replaced
	Occurrences int `json:"occurrences,omitempty"` // occurrences found (populated on a refusal)

	// write
	Created bool `json:"created,omitempty"` // the file did not exist before this write

	// both
	SizeBytes int64  `json:"size_bytes"`       // the whole file's size, after an edit
	SHA256    string `json:"sha256,omitempty"` // the whole file's hash, after an edit
}

// WriteFrame writes a single framed payload.
func WriteFrame(w io.Writer, t FrameType, payload []byte) error {
	if len(payload) > MaxFrame {
		return fmt.Errorf("protocol: frame too large: %d", len(payload))
	}
	var hdr [5]byte
	hdr[0] = byte(t)
	binary.BigEndian.PutUint32(hdr[1:], uint32(len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(payload) == 0 {
		return nil
	}
	_, err := w.Write(payload)
	return err
}

// ReadFrame reads a single framed payload.
func ReadFrame(r io.Reader) (FrameType, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[1:])
	if n > MaxFrame {
		return 0, nil, fmt.Errorf("protocol: frame too large: %d", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return 0, nil, err
	}
	return FrameType(hdr[0]), buf, nil
}

// WriteMessage encodes m as a FrameJSON frame.
func WriteMessage(w io.Writer, m Message) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return WriteFrame(w, FrameJSON, b)
}

// DecodeMessage parses a control message from an already-read JSON payload.
func DecodeMessage(payload []byte) (Message, error) {
	var m Message
	err := json.Unmarshal(payload, &m)
	return m, err
}

// ReadMessage reads the next frame and requires it to be a control message.
func ReadMessage(r io.Reader) (Message, error) {
	t, b, err := ReadFrame(r)
	if err != nil {
		return Message{}, err
	}
	if t != FrameJSON {
		return Message{}, fmt.Errorf("protocol: expected control frame, got type %d", t)
	}
	var m Message
	if err := json.Unmarshal(b, &m); err != nil {
		return Message{}, err
	}
	return m, nil
}

// ErrClosed is returned when the peer closes the connection cleanly mid-stream.
var ErrClosed = errors.New("protocol: connection closed")

// InstallProgress is device-local install state. wanctl never emits done: the
// portal confirms completion from a fresh online registration of Version.
type InstallProgress struct {
	Package string `json:"package"`
	Version string `json:"version"`
	Stage   string `json:"stage"`
	Reason  string `json:"reason,omitempty"`
}
