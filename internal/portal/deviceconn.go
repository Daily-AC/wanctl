package portal

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"wanctl/internal/console"
	"wanctl/internal/protocol"
)

// rpcTimeout bounds a single console RPC round-trip so half-open relayed
// connections are torn down and evicted from the pool. Var for tests.
var rpcTimeout = 12 * time.Second

const maxUnclaimedReplies = 16

// deviceConn drives one authenticated console session, demultiplexing RPC
// replies from unsolicited notifications and serializing outgoing RPCs.
type deviceConn struct {
	installProgress func(protocol.InstallProgress)
	conn            net.Conn
	rpcMu           sync.Mutex // serialize request/response round-trips
	wmu             sync.Mutex // serialize writes
	respCh          chan protocol.Message
	notifMu         sync.Mutex
	notifs          map[chan console.State]struct{}
	replyCh         map[chan protocol.Message]struct{}
	unclaimed       []protocol.Message // approval_replies received before first replies()
	closed          chan struct{}
	once            sync.Once
}

func newDeviceConn(conn net.Conn) *deviceConn {
	d := &deviceConn{
		conn:    conn,
		respCh:  make(chan protocol.Message, 1),
		notifs:  make(map[chan console.State]struct{}),
		replyCh: make(map[chan protocol.Message]struct{}),
		closed:  make(chan struct{}),
	}
	go d.readLoop()
	return d
}

func (d *deviceConn) readLoop() {
	defer d.close()
	for {
		m, err := protocol.ReadMessage(d.conn)
		if err != nil {
			return
		}
		switch m.Kind {
		case protocol.KindInstallProgress:
			var p protocol.InstallProgress
			if json.Unmarshal(m.Data, &p) == nil {
				d.notifMu.Lock()
				f := d.installProgress
				d.notifMu.Unlock()
				if f != nil {
					f(p)
				}
			}
		case protocol.KindApprovalNotif:
			var st console.State
			if json.Unmarshal(m.Data, &st) == nil {
				d.notifMu.Lock()
				broadcastChan(d.notifs, st)
				d.notifMu.Unlock()
			}
		case protocol.KindApprovalReply:
			// Unsolicited phone decision: never route to respCh. Buffer for the
			// first listener if nobody subscribed yet.
			d.notifMu.Lock()
			if len(d.replyCh) == 0 {
				if len(d.unclaimed) == maxUnclaimedReplies {
					d.unclaimed = d.unclaimed[1:]
				}
				d.unclaimed = append(d.unclaimed, m)
			}
			broadcastChan(d.replyCh, m)
			d.notifMu.Unlock()
		default:
			select {
			case d.respCh <- m:
			case <-d.closed:
				return
			}
		}
	}
}

func broadcastChan[T any](set map[chan T]struct{}, v T) {
	for ch := range set {
		select {
		case ch <- v:
		default:
		}
	}
}

func closeSubscribers[T any](set map[chan T]struct{}) {
	for ch := range set {
		delete(set, ch)
		close(ch)
	}
}

func subscribeChan[T any](d *deviceConn, set map[chan T]struct{}, buf int, onAdd func(chan T)) (<-chan T, func()) {
	ch := make(chan T, buf)
	d.notifMu.Lock()
	select {
	case <-d.closed:
		close(ch)
		d.notifMu.Unlock()
		return ch, func() {}
	default:
		set[ch] = struct{}{}
		if onAdd != nil {
			onAdd(ch)
		}
	}
	d.notifMu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			d.notifMu.Lock()
			// Only the map-entry holder closes ch, preventing double-close with d.close().
			if _, ok := set[ch]; ok {
				delete(set, ch)
				close(ch)
			}
			d.notifMu.Unlock()
		})
	}
}

func (d *deviceConn) rpc(req protocol.Message) (protocol.Message, error) {
	return d.rpcWithin(req, rpcTimeout)
}

func (d *deviceConn) rpcOK(req protocol.Message) error {
	_, err := d.rpc(req)
	return err
}

func (d *deviceConn) rpcWithin(req protocol.Message, timeout time.Duration) (protocol.Message, error) {
	d.rpcMu.Lock()
	defer d.rpcMu.Unlock()
	return d.rpcLocked(req, timeout)
}

type deviceRefusedError struct{ reason string }

func (e *deviceRefusedError) Error() string { return e.reason }

var errDeviceBusy = errors.New("device busy")

func (d *deviceConn) tryRPCWithin(req protocol.Message, timeout time.Duration) (protocol.Message, error) {
	if !d.rpcMu.TryLock() {
		return protocol.Message{}, errDeviceBusy
	}
	defer d.rpcMu.Unlock()
	return d.rpcLocked(req, timeout)
}

func (d *deviceConn) rpcLocked(req protocol.Message, timeout time.Duration) (protocol.Message, error) {
	d.wmu.Lock()
	err := protocol.WriteMessage(d.conn, req)
	d.wmu.Unlock()
	if err != nil {
		d.close()
		select {
		case <-d.respCh:
		default:
		}
		return protocol.Message{}, err
	}
	select {
	case m := <-d.respCh:
		if m.Kind == protocol.KindError {
			reason := m.Reason
			if reason == "" {
				_ = json.Unmarshal(m.Data, &reason)
			}
			return m, &deviceRefusedError{reason: reason}
		}
		return m, nil
	case <-d.closed:
		return protocol.Message{}, fmt.Errorf("device connection closed")
	case <-time.After(timeout):
		d.close()
		return protocol.Message{}, fmt.Errorf("device did not respond within %s (re-dialing)", timeout)
	}
}

func decodeState(m protocol.Message, err error) (console.State, error) {
	if err != nil {
		return console.State{}, err
	}
	var st console.State
	return st, json.Unmarshal(m.Data, &st)
}

func (d *deviceConn) state() (console.State, error) {
	return decodeState(d.rpc(protocol.Message{Kind: protocol.KindConsoleState}))
}

func (d *deviceConn) stateIfIdle(timeout time.Duration) (console.State, error) {
	return decodeState(d.tryRPCWithin(protocol.Message{Kind: protocol.KindConsoleState}, timeout))
}

func (d *deviceConn) decide(id, verdict, approver string) error {
	return d.rpcOK(protocol.Message{Kind: protocol.KindDecide, ApprovalID: id, Verdict: verdict, Approver: approver})
}

func (d *deviceConn) decideFound(id, verdict, approver string) (bool, error) {
	m, err := d.rpc(protocol.Message{Kind: protocol.KindDecide, ApprovalID: id, Verdict: verdict, Approver: approver})
	if err != nil {
		return false, err
	}
	return m.Verdict == "ok", nil
}

func (d *deviceConn) grantOnce(kind, pattern, fp, cwd string, ttl time.Duration, approver string) error {
	return d.rpcOK(protocol.Message{
		Kind: protocol.KindGrantOnce, RuleKind: kind, Pattern: pattern, FP: fp, Cwd: cwd,
		TimeoutSec: int(ttl / time.Second), Approver: approver,
	})
}

func (d *deviceConn) approvalPush(card protocol.ApprovalCard, timeout time.Duration) error {
	data, err := json.Marshal(card)
	if err != nil {
		return err
	}
	_, err = d.rpcWithin(protocol.Message{Kind: protocol.KindApprovalPush, Data: data}, timeout)
	return err
}

func (d *deviceConn) replies() (<-chan protocol.Message, func()) {
	return subscribeChan(d, d.replyCh, maxUnclaimedReplies, func(ch chan protocol.Message) {
		for _, m := range d.unclaimed {
			ch <- m
		}
		d.unclaimed = nil
	})
}

var errPairingGone = errors.New("pairing_gone")

// pairDecide trusts or denies a pending pairing; an agent refusal comes back in Data.
func (d *deviceConn) pairDecide(fp, verdict string) error {
	m, err := d.rpc(protocol.Message{Kind: protocol.KindPairDecide, FP: fp, Verdict: verdict})
	if err != nil {
		return err
	}
	var reason string
	if len(m.Data) > 0 && json.Unmarshal(m.Data, &reason) == nil && reason != "" {
		return errPairingGone
	}
	return nil
}

func (d *deviceConn) untrust(fp string) error {
	return d.rpcOK(protocol.Message{Kind: protocol.KindTrustRevoke, FP: fp})
}

func (d *deviceConn) addRule(kind, pattern, dir, scope string) error {
	return d.rpcOK(protocol.Message{Kind: protocol.KindRuleAdd, RuleKind: kind, Pattern: pattern, Dir: dir, Scope: scope})
}

func (d *deviceConn) removeRule(i int) error {
	return d.rpcOK(protocol.Message{Kind: protocol.KindRuleRm, Index: i})
}

func (d *deviceConn) setApprovalTimeout(sec int) (int, error) {
	m, err := d.rpc(protocol.Message{Kind: protocol.KindTimeoutSet, TimeoutSec: sec})
	if err != nil {
		return 0, err
	}
	return m.TimeoutSec, nil
}

func (d *deviceConn) setMode(mode string) error {
	return d.rpcOK(protocol.Message{Kind: protocol.KindModeSet, ConsoleMode: mode})
}

func (d *deviceConn) logs(logType, grep, since string, limit int) (json.RawMessage, error) {
	m, err := d.rpc(protocol.Message{Kind: protocol.KindLogs, LogType: logType, Grep: grep, Since: since, Limit: limit})
	if err != nil {
		return nil, err
	}
	if len(m.Data) == 0 {
		return json.RawMessage("[]"), nil
	}
	return m.Data, nil
}

func (d *deviceConn) subscribe() (<-chan console.State, func()) {
	return subscribeChan(d, d.notifs, 8, nil)
}

func (d *deviceConn) alive() bool {
	select {
	case <-d.closed:
		return false
	default:
		return true
	}
}

func (d *deviceConn) close() {
	d.once.Do(func() {
		close(d.closed)
		d.conn.Close()
		d.notifMu.Lock()
		closeSubscribers(d.notifs)
		closeSubscribers(d.replyCh)
		d.notifMu.Unlock()
	})
}

func (d *deviceConn) pairADB(port int, code string) error {
	reply, err := d.rpcWithin(protocol.Message{Kind: protocol.KindADBPair, PairPort: port, PairCode: code}, 40*time.Second)
	if err != nil {
		return err
	}
	if reply.Kind != protocol.KindADBPair {
		return fmt.Errorf("device does not support ADB pairing; update its Android app")
	}
	return nil
}

// approvalGeneration identifies one connection; close() closes it synchronously
// before waking subscribers.
func (d *deviceConn) approvalGeneration() <-chan struct{} { return d.closed }
