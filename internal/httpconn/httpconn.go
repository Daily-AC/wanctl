// Package httpconn provides a net.Conn that tunnels bytes over plain HTTP, so
// the end-to-end TLS handshake and framed protocol can run through any reverse
// proxy — including ones (like thunderbox's nginx edge) that strip the WebSocket
// Upgrade header AND buffer streaming responses. It is the proxy-agnostic
// alternative to wsconn.
//
// A session uses two HTTP request shapes against the relay, both finite
// request/response pairs (no upgrade, no streaming body) so a buffering proxy
// forwards them promptly:
//
//	up:   POST /h/up?session=&role=     — one request per Write, body = bytes.
//	down: GET  /h/down?session=&role=&ack= — long-poll: returns available bytes
//	      (200), 204 if none within the poll window (client re-polls), or 410 when
//	      the session is closed (-> io.EOF).
//
// The down direction is acknowledged. Every data-bearing 200 carries a
// monotonic X-Wanctl-Down-Seq, and the next poll reports the highest sequence
// the reader has fully received in ack=. The relay holds a delivered chunk
// until it is acked and re-sends it otherwise, because an HTTP response that
// only half arrives would otherwise punch a hole in the middle of the
// end-to-end TLS stream — which the TLS layer reports, several minutes into a
// slow push, as "tls: bad record MAC" (issue #57).
//
// Re-polling after a response the carrier failed to deliver is safe only
// against a relay that does hold that chunk. A relay from before this protocol
// dequeues before it answers, so the same retry would resume at the chunk after
// the lost bytes and skip them silently. The relay therefore marks every
// /h/down answer with X-Wanctl-Down-Ack, and a reader that has not seen it on
// this session fails the read instead of retrying.
package httpconn

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"wanctl/internal/admission"
	"wanctl/internal/httpstream"
	"wanctl/internal/limits"
	"wanctl/internal/relayhttp"
)

type conn struct {
	base          string // http(s)://host
	session       string
	role          string
	token         string
	downURLPrefix string // base + "/h/down?session=...&role=...&ack="
	upURLPrefix   string // base + "/h/up?session=...&role=...&seq="
	closeURL      string // base + "/h/close?session=...&role=..."
	clock         httpstream.Clock
	hc            *http.Client
	laneClients   [laneCount]*http.Client
	laneMu        sync.Mutex
	laneBusy      [2][laneCount]int // upload, download; lane 0 can multiplex small uploads
	laneWake      chan struct{}

	readM        sync.Mutex
	leftover     []byte
	leftoverSlab *downSlab
	eof          bool
	endErr       error  // what Read returns at the end instead of io.EOF, when the relay said why
	ackSeq       uint64 // highest down-poll sequence fully received
	ackable      bool   // the relay has answered this session with the ack protocol
	downMax      int    // bytes this reader asks one down poll to carry
	downWindow   atomic.Bool
	batch        *downBatch
	prefetchWG   sync.WaitGroup
	closeCtx     context.Context
	closeCancel  context.CancelFunc

	writeM     sync.Mutex
	pending    []byte
	flushTimer *time.Timer
	flushGen   uint64
	closed     bool
	upSeq      uint64 // sequence of the last /h/up handed out

	// upOrdered is set once the relay has said it orders sequenced writes.
	// Until then uploads go one at a time, as every older relay requires.
	upOrdered atomic.Bool
	upSlots   chan struct{} // one token per /h/up allowed in flight
	upWG      sync.WaitGroup

	errM     sync.Mutex
	writeErr error // first upload failure; every later Write and Read reports it
}

const (
	DownWindowSize = 4
	// laneCount is how many relay connections a process moves session bytes
	// over. Lane 0 is the one relayhttp.Shared keeps warm, and it carries what
	// has to stay fast: an agent's /h/poll, every new session's handshake and
	// every small write. Anything queued on that connection behind a bulk
	// request waits for the bulk to cross the link first, on a slow uplink 8-22
	// s per hop (a device serving a pull at 0.3-0.7 MB/s, 2026-10-13), long
	// enough for the relay to take the agent's poll for silence and end every
	// session it held. So bulk never takes lane 0: full upload batches and
	// windowed downloads stripe over lanes 1..DownWindowSize, one lane per
	// poll the download window keeps in flight, which is the four connections
	// bulk had when it still shared lane 0.
	laneCount = 1 + DownWindowSize
	// writeBatchBytes is as much as the relay accepts in one /h/up. Upload is
	// one request at a time, so it cannot move more than a batch per round
	// trip: at the 0.5 s round trip of a CDN edge on another continent, 256 KiB
	// batches capped a push at about 400 KiB/s whatever the link could carry.
	writeBatchBytes = int(limits.RelayHTTPUploadBytes)
	writeFlushDelay = 5 * time.Millisecond

	// upWindow is how many /h/up a writer keeps in flight once the relay
	// orders them. One at a time moved a batch per round trip, about 1 MiB/s
	// at the round trip of a CDN edge on another continent.
	upWindow = 2 * DownWindowSize
	// upAttempts bounds retries of one /h/up. Retrying is safe only against a
	// relay that orders writes, because it recognises the repeat by its
	// sequence and does not queue it twice.
	upAttempts   = 4
	upRetryDelay = 250 * time.Millisecond

	// UpSeqParam carries a write's place in its direction's stream, starting
	// at 1. UpSeqCapabilityHeader is how a relay says it holds out-of-order
	// writes until the gap fills and drops repeats.
	UpSeqParam                 = "seq"
	UpSeqCapabilityHeader      = "X-Wanctl-Up-Seq"
	DownWindowCapabilityHeader = "X-Wanctl-Down-Window"
	DownWantParam              = "want"

	// DownSeqHeader carries the sequence number of a data-bearing down-poll
	// response; DownAckParam is the query parameter the next poll reports the
	// last fully received sequence in. A poll without DownAckParam is a
	// pre-acknowledgement client and the relay serves it the old way.
	DownSeqHeader = "X-Wanctl-Down-Seq"
	DownAckParam  = "ack"

	// DownAckCapabilityHeader is how a relay says it holds a delivered chunk
	// until it is acked. A relay without it dequeues before it answers, so a
	// poll it failed to deliver is bytes that no longer exist anywhere and
	// re-polling would resume at the chunk after them. Retrying is therefore
	// gated on having seen this (or a sequence header) on this session.
	DownAckCapabilityHeader = "X-Wanctl-Down-Ack"

	// SessionEndHeader rides on a 410 for a session the relay ended itself,
	// naming why. "device-gone" is the one value a reader acts on today.
	SessionEndHeader = "X-Wanctl-Session-End"

	// DownMaxParam is the most bytes the reader wants in one down-poll
	// response. A relay that does not know it answers with its own cap.
	DownMaxParam = "max"

	// downPollAttempts bounds how many times one Read retries a down poll that
	// the carrier failed to deliver. The relay still holds the chunk, so a
	// retry is a re-send rather than a hole; the bound is what stops a
	// permanently broken link from spinning forever.
	downPollAttempts = 6
	downRetryDelay   = 250 * time.Millisecond

	// A reader starts by asking for the chunk every relay has always served
	// and doubles it while full chunks keep arriving quickly: each poll costs
	// a round trip and a fresh HTTP stream, so bigger chunks move bulk data
	// several times faster on a CDN path. A chunk that takes long to arrive
	// halves it again, so one response stays well inside the client's
	// five-minute request bound on a slow link.
	downMaxFloor   = 2 << 20
	downMaxCeiling = 16 << 20
	downGrowWithin = 4 * time.Second

	// laneZeroDownMax is the most a device's down poll without want asks for
	// once the relay serves the download window. That poll rides lane 0, and
	// on a device every byte of its answer delays the agent's /h/poll and
	// every controller's handshake: the first 2 MiB of a push at 400 KB/s held
	// a status up for 7.5 s. A full answer opens the window, which carries the
	// rest over the bulk lanes, at the cost of a round trip on 256 KiB-1 MiB
	// pushes. A controller does not cap it: its lane 0 carries only its own
	// sessions, and capping cost every 256 KiB-2 MiB pull 0.2 s or more, its
	// bulk lanes being cold in a fresh process.
	laneZeroDownMax = 256 << 10

	// maxRetainedPending caps how large a backing array c.pending keeps across
	// idle intervals after a flush drains it to empty.
	maxRetainedPending = 64 << 10
)

type upBody struct {
	r      bytes.Reader
	slab   *upSlab
	closed atomic.Bool
}

func (b *upBody) Read(p []byte) (int, error) {
	return b.r.Read(p)
}

func (b *upBody) WriteTo(w io.Writer) (int64, error) {
	return b.r.WriteTo(w)
}

func (b *upBody) Close() error {
	if b.closed.Swap(true) {
		return nil
	}
	if b.slab != nil {
		b.slab.release()
	}
	return nil
}

// upSlab is a reference-counted pooled 1 MiB upload buffer. Reference counting
// guarantees the slab returns to upSlabPool only after both post and every
// http.Transport writeLoop reading req.Body have closed their references,
// establishing a happens-before edge even when a relay replies early (e.g. 503)
// before draining the request body.
type upSlab struct {
	buf       []byte
	refs      atomic.Int32
	firstBody upBody
	getBody   func() (io.ReadCloser, error)
}

func (s *upSlab) retain() {
	if s != nil {
		s.refs.Add(1)
	}
}

func (s *upSlab) release() {
	if s == nil {
		return
	}
	if s.refs.Add(-1) == 0 {
		upSlabPool.Put(s)
	}
}

func (s *upSlab) newBody() (io.ReadCloser, error) {
	s.retain()
	b := &upBody{slab: s}
	b.r.Reset(s.buf)
	return b, nil
}

var upSlabPool = sync.Pool{
	New: func() any {
		s := &upSlab{buf: make([]byte, writeBatchBytes)}
		s.firstBody.slab = s
		s.getBody = s.newBody
		return s
	},
}

func acquireUpSlab() *upSlab {
	s := upSlabPool.Get().(*upSlab)
	s.refs.Store(1)
	return s
}

// downSlab is a pooled download buffer. probe sits inside the struct so
// readDownBody can verify clean EOF after io.ReadFull without allocating a
// separate 1-byte scratch slice on the heap.
type downSlab struct {
	buf   []byte
	tier  int
	probe [1]byte
}

var downSlabSizes = [...]int{
	64 << 10,
	256 << 10,
	1 << 20,
	4 << 20,
	downMaxCeiling,
}

var downSlabPools [len(downSlabSizes)]sync.Pool

func init() {
	for i, sz := range downSlabSizes {
		tier, size := i, sz
		downSlabPools[tier].New = func() any {
			return &downSlab{
				buf:  make([]byte, size),
				tier: tier,
			}
		}
	}
}

func acquireDownSlab(n int) *downSlab {
	for i, sz := range downSlabSizes {
		if n <= sz {
			return downSlabPools[i].Get().(*downSlab)
		}
	}
	return nil
}

func releaseDownSlab(slab *downSlab) {
	if slab == nil || slab.tier < 0 || slab.tier >= len(downSlabPools) {
		return
	}
	downSlabPools[slab.tier].Put(slab)
}

// readDownBody reads an HTTP 200 /h/down response body using a pooled slab when
// Content-Length is known and bounded, avoiding io.ReadAll's doubling copies.
func readDownBody(resp *http.Response) ([]byte, *downSlab, error) {
	if resp.ContentLength == 0 && (resp.Body == http.NoBody || resp.Header.Get("Content-Length") != "") {
		return nil, nil, nil
	}
	if resp.ContentLength > 0 && resp.ContentLength <= downMaxCeiling {
		cl := int(resp.ContentLength)
		slab := acquireDownSlab(cl)
		buf := slab.buf[:cl:cl]
		if _, err := io.ReadFull(resp.Body, buf); err != nil {
			releaseDownSlab(slab)
			return nil, nil, err
		}
		// Probe for clean EOF so HTTP/2 streams drain any trailing END_STREAM
		// without RST_STREAM and truncating wrappers (e.g. cutBody) fire even
		// on exact length boundaries.
		tn, terr := resp.Body.Read(slab.probe[:])
		for empty := 0; tn == 0 && terr == nil; empty++ {
			if empty >= 100 {
				terr = io.ErrNoProgress
				break
			}
			tn, terr = resp.Body.Read(slab.probe[:])
		}
		if tn > 0 {
			// Only reachable with a mock RoundTripper whose body exceeds its
			// declared ContentLength; fall back to returning all bytes.
			var rest []byte
			if terr == nil {
				rest, terr = io.ReadAll(resp.Body)
			}
			if terr != nil && terr != io.EOF {
				releaseDownSlab(slab)
				return nil, nil, terr
			}
			out := make([]byte, cl+tn+len(rest))
			copy(out, buf)
			copy(out[cl:], slab.probe[:tn])
			copy(out[cl+tn:], rest)
			releaseDownSlab(slab)
			return out, nil, nil
		}
		if terr != io.EOF {
			releaseDownSlab(slab)
			return nil, nil, terr
		}
		return buf, slab, nil
	}
	data, err := io.ReadAll(resp.Body)
	return data, nil, err
}

// downShrinkPast is how long a chunk may take before the next one is halved;
// a variable so tests need not wait it out.
var downShrinkPast = 30 * time.Second

// ErrDeviceGone is what a session's reader gets when the relay ended the
// session because the device's agent went offline or was restarted. It is not
// io.EOF: the far side did not finish, and a controller waiting on a command
// has to say so rather than report a clean end or a timeout.
var ErrDeviceGone = errors.New("device disconnected: its agent went offline or restarted mid-session, so whatever it was running may or may not have finished")

// Dial constructs a net.Conn for a session/role. base is the relay's HTTP origin
// (http:// or https://, or ws(s):// which is normalized). No network I/O happens
// here; the first Read long-polls the down channel.
func Dial(ctx context.Context, base, session, role, token string) (net.Conn, error) {
	return DialWith(ctx, base, session, role, token, nil)
}

// DialWith is Dial with an explicit *http.Client for the up/down requests. A nil
// client uses the package default. Tests use it to inject a carrier that drops,
// delays or truncates responses.
func DialWith(ctx context.Context, base, session, role, token string, hc *http.Client) (net.Conn, error) {
	return DialWithClock(ctx, base, session, role, token, hc, nil)
}

// DialWithClock is DialWith with an explicit Clock seam so deterministic
// simulation tests can fast-forward retry and timeout delays without wall-clock sleeps.
func DialWithClock(ctx context.Context, base, session, role, token string, hc *http.Client, clk httpstream.Clock) (net.Conn, error) {
	httpBase, err := relayhttp.RelayHTTPOrigin(base)
	if err != nil {
		return nil, err
	}
	explicit := hc != nil
	if hc == nil {
		hc = defaultClient()
	}
	if clk == nil {
		clk = httpstream.RealClock{}
	}
	sessionRole := "session=" + url.QueryEscape(session) + "&role=" + url.QueryEscape(role)
	c := &conn{
		base:          httpBase,
		session:       session,
		role:          role,
		token:         token,
		downURLPrefix: httpBase + "/h/down?" + sessionRole + "&" + DownAckParam + "=",
		upURLPrefix:   httpBase + "/h/up?" + sessionRole + "&" + UpSeqParam + "=",
		closeURL:      httpBase + "/h/close?" + sessionRole,
		clock:         clk,
		hc:            hc,
		laneWake:      make(chan struct{}),
		upSlots:       make(chan struct{}, upWindow),
		downMax:       downMaxFloor,
	}
	c.closeCtx, c.closeCancel = context.WithCancel(context.Background())
	c.laneClients[0] = hc
	if explicit {
		for i := 1; i < laneCount; i++ {
			c.laneClients[i] = hc
		}
	}
	return c, nil
}

func (c *conn) downURL(ack, want uint64, limit int) string {
	var stack [256]byte
	buf := append(stack[:0], c.downURLPrefix...)
	buf = strconv.AppendUint(buf, ack, 10)
	buf = append(buf, "&"+DownMaxParam+"="...)
	buf = strconv.AppendInt(buf, int64(limit), 10)
	if want != 0 {
		buf = append(buf, "&"+DownWantParam+"="...)
		buf = strconv.AppendUint(buf, want, 10)
	}
	return string(buf)
}

func (c *conn) upURL(seq uint64) string {
	var stack [256]byte
	buf := append(stack[:0], c.upURLPrefix...)
	buf = strconv.AppendUint(buf, seq, 10)
	return string(buf)
}

func (c *conn) closeURLWithSeq(seq uint64) string {
	if seq == 0 {
		return c.closeURL
	}
	var stack [256]byte
	buf := append(stack[:0], c.closeURL...)
	buf = append(buf, "&"+UpSeqParam+"="...)
	buf = strconv.AppendUint(buf, seq, 10)
	return string(buf)
}

// MarkOrdered records that the relay announced write ordering before the
// session carried a byte, on /h/dial or /h/poll, so the first write can go out
// without waiting for an /h/up answer to say so. It is a no-op on any other
// net.Conn.
func MarkOrdered(nc net.Conn) {
	if c, ok := nc.(*conn); ok {
		c.upOrdered.Store(true)
	}
}

// MarkWindow records the download-window capability carried by /h/dial or
// /h/poll, before the first /h/down response can advertise it itself.
// A relay that serves numbered download windows always speaks the acknowledged
// down protocol, so the first /h/down can safely retry across a transient drop.
func MarkWindow(nc net.Conn) {
	if c, ok := nc.(*conn); ok {
		c.downWindow.Store(true)
		c.readM.Lock()
		c.ackable = true
		c.readM.Unlock()
	}
}

func defaultClient() *http.Client {
	// The shared relay transport bounds the wait for response headers; the
	// whole request still has a bound, generous enough that a full
	// maxDrainBytes response downloads well inside it on the 60 KB/s link from
	// issue #57 (about 34 s) even after the poll parked on the relay first.
	return &http.Client{Transport: relayhttp.Shared(), Timeout: 5 * time.Minute}
}

var sharedLanes struct {
	sync.Mutex
	clients [laneCount]*http.Client
}

func processLane(i int) *http.Client {
	sharedLanes.Lock()
	defer sharedLanes.Unlock()
	if sharedLanes.clients[i] == nil {
		transport := http.RoundTripper(relayhttp.Shared())
		if i != 0 {
			transport = relayhttp.New(nil)
		}
		sharedLanes.clients[i] = &http.Client{Transport: transport, Timeout: 5 * time.Minute}
	}
	return sharedLanes.clients[i]
}

func (c *conn) laneClient(i int) *http.Client {
	c.laneMu.Lock()
	defer c.laneMu.Unlock()
	if c.laneClients[i] == nil {
		c.laneClients[i] = processLane(i)
	}
	return c.laneClients[i]
}

// acquireLane takes a free bulk lane for one request in direction, trying
// start first. It never hands out lane 0 (see laneCount).
func (c *conn) acquireLane(direction, start int) int {
	for {
		c.laneMu.Lock()
		for i, j := start, 0; j < laneCount-1; i, j = nextBulkLane(i), j+1 {
			if c.laneBusy[direction][i] == 0 {
				c.laneBusy[direction][i] = 1
				c.laneMu.Unlock()
				return i
			}
		}
		wake := c.laneWake
		c.laneMu.Unlock()
		<-wake
	}
}

// nextBulkLane is the bulk lane after lane i, wrapping from the last to lane 1.
func nextBulkLane(i int) int { return i%(laneCount-1) + 1 }

func (c *conn) reserveLaneZero(direction int) {
	c.laneMu.Lock()
	c.laneBusy[direction][0]++
	c.laneMu.Unlock()
}

func (c *conn) releaseLane(direction, i int) {
	c.laneMu.Lock()
	c.laneBusy[direction][i]--
	close(c.laneWake)
	c.laneWake = make(chan struct{})
	c.laneMu.Unlock()
}

func (c *conn) closeFailedLane(i int) {
	if tr, ok := c.laneClient(i).Transport.(interface{ CloseIdleConnections() }); ok {
		tr.CloseIdleConnections()
	}
}

type downResult struct {
	want    uint64
	max     int
	data    []byte
	slab    *downSlab
	seq     uint64
	status  int
	ackable bool
	window  bool
	retried bool   // a response body was cut short before this complete result
	end     string // SessionEndHeader on a 410
	took    time.Duration
	err     error
}

func (r *downResult) release() {
	if r.slab != nil {
		releaseDownSlab(r.slab)
		r.slab = nil
		r.data = nil
	}
}

type downBatch struct {
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	results   chan downResult
	pending   map[uint64]downResult
	next, end uint64
}

// downPoll retries the same numbered chunk on a different lane after a
// carrier failure. A poll without want keeps the legacy single-request shape.
func (c *conn) downPoll(ctx context.Context, ack, want uint64, limit int, retryable bool) downResult {
	nextLane := 1
	hadBodyFailure := false
	rawURL := c.downURL(ack, want, limit)
	for attempt := 1; attempt <= downPollAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return downResult{want: want, err: err}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return downResult{want: want, err: err}
		}
		admission.SetBearer(req, c.token)
		lane := 0
		if want != 0 {
			lane = c.acquireLane(1, nextLane)
		}
		resp, err := c.laneClient(lane).Do(req)
		result := downResult{want: want, max: limit}
		if err == nil {
			result.status = resp.StatusCode
			result.end = resp.Header.Get(SessionEndHeader)
			result.ackable = resp.Header.Get(DownAckCapabilityHeader) == "1"
			result.window = resp.Header.Get(DownWindowCapabilityHeader) == "4"
			result.seq, _ = strconv.ParseUint(resp.Header.Get(DownSeqHeader), 10, 64)
			if result.seq != 0 {
				result.ackable = true
			}
			if resp.StatusCode == http.StatusOK {
				startedBody := c.clock.Now()
				result.data, result.slab, err = readDownBody(resp)
				result.took = c.clock.Now().Sub(startedBody)
			}
			resp.Body.Close()
		}
		if want != 0 {
			c.releaseLane(1, lane)
		}
		if err == nil {
			result.retried = hadBodyFailure
			return result
		}
		if result.status == http.StatusOK {
			hadBodyFailure = true
		}
		c.closeFailedLane(lane)
		if ctx.Err() != nil {
			return downResult{want: want, err: ctx.Err()}
		}
		if !retryable && !result.ackable {
			return downResult{want: want, err: fmt.Errorf("down poll failed and cannot be retried: %w (this relay has not answered with %s, so it does not hold undelivered bytes)", err, DownAckCapabilityHeader)}
		}
		if attempt == downPollAttempts {
			return downResult{want: want, err: fmt.Errorf("down poll failed %d times in a row: %w", attempt, err)}
		}
		retryable = true
		nextLane = nextBulkLane(lane)
		select {
		case <-c.clock.After(downRetryDelay):
		case <-ctx.Done():
			return downResult{want: want, err: ctx.Err()}
		}
	}
	panic("unreachable")
}

func (c *conn) startBatch() {
	ctx, cancel := context.WithCancel(c.closeCtx)
	b := &downBatch{ctx: ctx, cancel: cancel, results: make(chan downResult, DownWindowSize), pending: make(map[uint64]downResult), next: c.ackSeq + 1, end: c.ackSeq + DownWindowSize}
	c.batch = b
	ack := c.ackSeq
	for want := b.next; want <= b.end; want++ {
		c.launchPoll(b, ack, want)
	}
}

func (c *conn) launchPoll(b *downBatch, ack, want uint64) {
	limit := min(c.downMax, 4<<20)
	c.prefetchWG.Add(1)
	b.wg.Add(1)
	go func() {
		defer c.prefetchWG.Done()
		defer b.wg.Done()
		b.results <- c.downPoll(b.ctx, ack, want, limit, true)
	}()
}

func (c *conn) extendBatch() {
	b := c.batch
	b.end++
	c.launchPoll(b, c.ackSeq, b.end)
}

func (c *conn) stopBatch() {
	if c.batch == nil {
		return
	}
	b := c.batch
	b.cancel()
	b.wg.Wait()
	for k, r := range b.pending {
		r.release()
		delete(b.pending, k)
	}
	for {
		select {
		case r := <-b.results:
			r.release()
		default:
			c.batch = nil
			return
		}
	}
}

func (c *conn) nextBatchResult() downResult {
	b := c.batch
	for {
		if r, ok := b.pending[b.next]; ok {
			delete(b.pending, b.next)
			b.next++
			return r
		}
		select {
		case r := <-b.results:
			b.pending[r.want] = r
		case <-c.closeCtx.Done():
			return downResult{err: io.EOF}
		}
	}
}

func (c *conn) Read(p []byte) (int, error) {
	c.readM.Lock()
	defer c.readM.Unlock()
	if err := c.flushWrites(); err != nil {
		return 0, err
	}
	if len(c.leftover) > 0 {
		n := copy(p, c.leftover)
		c.leftover = c.leftover[n:]
		if len(c.leftover) == 0 {
			// An empty tail still points into the chunk; drop it and return
			// its slab to the pool now rather than when the next one arrives.
			c.leftover = nil
			releaseDownSlab(c.leftoverSlab)
			c.leftoverSlab = nil
		}
		return n, nil
	}
	if c.eof {
		if c.endErr != nil {
			return 0, c.endErr
		}
		return 0, io.EOF
	}
	for {
		if c.isClosed() {
			return 0, io.EOF
		}
		if err := c.uploadErr(); err != nil {
			return 0, err
		}
		var r downResult
		windowed := c.batch != nil
		if windowed {
			r = c.nextBatchResult()
		} else {
			limit := c.downMax
			if c.role == "agent" && c.downWindow.Load() {
				limit = min(limit, laneZeroDownMax)
			}
			r = c.downPoll(c.closeCtx, c.ackSeq, 0, limit, c.ackable)
		}
		if r.err != nil {
			r.release()
			if windowed {
				c.stopBatch()
			}
			if c.isClosed() {
				return 0, io.EOF
			}
			return 0, r.err
		}
		if r.ackable {
			c.ackable = true
		}
		if r.window {
			c.downWindow.Store(true)
		}
		switch r.status {
		case http.StatusNoContent:
			r.release()
			if windowed {
				c.stopBatch()
			}
			continue
		case http.StatusOK:
			if windowed && r.seq != r.want {
				r.release()
				c.stopBatch()
				return 0, fmt.Errorf("down poll: want %d received sequence %d", r.want, r.seq)
			}
			if r.retried {
				c.adjustDownMax(len(r.data), r.took, io.ErrUnexpectedEOF)
			} else {
				c.adjustDownMax(len(r.data), r.took, nil)
			}
			if r.seq > 0 {
				if r.seq <= c.ackSeq {
					r.release()
					continue
				}
				c.ackSeq = r.seq
			}
			if windowed && len(r.data) < r.max && c.batch != nil {
				c.stopBatch()
			}
			if !windowed && c.downWindow.Load() && len(r.data) == r.max {
				c.startBatch()
			} else if windowed && c.batch != nil && len(r.data) == r.max {
				c.extendBatch()
			}
			if len(r.data) == 0 {
				r.release()
				continue
			}
			n := copy(p, r.data)
			if n < len(r.data) {
				c.leftover = r.data[n:]
				c.leftoverSlab = r.slab
			} else {
				r.release()
			}
			return n, nil
		case http.StatusGone, http.StatusNotFound:
			r.release()
			if windowed {
				c.stopBatch()
			}
			c.eof = true
			if r.end == "device-gone" {
				c.endErr = ErrDeviceGone
				return 0, ErrDeviceGone
			}
			return 0, io.EOF
		default:
			r.release()
			if windowed {
				c.stopBatch()
			}
			return 0, fmt.Errorf("down poll: relay returned %d", r.status)
		}
	}
}

// adjustDownMax sizes the next poll's chunk from how the last one arrived.
func (c *conn) adjustDownMax(n int, took time.Duration, readErr error) {
	switch {
	case readErr != nil || took > downShrinkPast:
		c.downMax = max(c.downMax/2, downMaxFloor)
	case n >= c.downMax && took < downGrowWithin:
		c.downMax = min(c.downMax*2, downMaxCeiling)
	}
}

func (c *conn) Write(p []byte) (int, error) {
	c.writeM.Lock()
	defer c.writeM.Unlock()
	if c.closed {
		return 0, io.ErrClosedPipe
	}
	if err := c.uploadErr(); err != nil {
		return 0, err
	}
	total := len(p)
	if len(c.pending)+len(p) >= writeBatchBytes {
		// The timer was armed for bytes that are about to go out in this
		// batch. Left running, it fires while the batch is in flight and then
		// posts whatever tail the batch left behind as a request of its own,
		// which doubled the round trips of every bulk transfer.
		c.stopFlushTimerLocked()
	}
	if len(c.pending) > 0 && len(c.pending)+len(p) >= writeBatchBytes {
		slab := acquireUpSlab()
		buf := slab.buf[:writeBatchBytes:writeBatchBytes]
		n := copy(buf, c.pending)
		need := writeBatchBytes - n
		copy(buf[n:], p[:need])
		p = p[need:]
		c.pending = c.pending[:0]
		if err := c.sendSlabLocked(slab, buf); err != nil {
			return 0, err
		}
	}
	for len(p) >= writeBatchBytes {
		slab := acquireUpSlab()
		buf := slab.buf[:writeBatchBytes:writeBatchBytes]
		copy(buf, p[:writeBatchBytes])
		p = p[writeBatchBytes:]
		if err := c.sendSlabLocked(slab, buf); err != nil {
			return 0, err
		}
	}
	if len(p) > 0 {
		c.pending = append(c.pending, p...)
	}
	if len(c.pending) > 0 && c.flushTimer == nil {
		c.flushGen++
		gen := c.flushGen
		c.flushTimer = afterFunc(writeFlushDelay, func() { c.flushTimerFired(gen) })
	}
	return total, nil
}

// afterFunc arms the write flush timer. Tests replace it to decide when the
// delay has passed instead of racing the scheduler against 5 ms.
var afterFunc = time.AfterFunc

func (c *conn) flushTimerFired(gen uint64) {
	c.writeM.Lock()
	defer c.writeM.Unlock()
	if c.flushTimer == nil || c.flushGen != gen {
		return
	}
	c.flushTimer = nil
	if c.closed || c.uploadErr() != nil || len(c.pending) == 0 {
		return
	}
	c.sendLocked(len(c.pending))
}

// flushWrites hands every pending byte to an upload. Against a relay that
// orders writes it does not wait for them to land: the down poll that follows
// can run alongside, and the relay still queues the bytes in order.
func (c *conn) flushWrites() error {
	c.writeM.Lock()
	defer c.writeM.Unlock()
	if err := c.uploadErr(); err != nil {
		return err
	}
	c.stopFlushTimerLocked()
	if len(c.pending) == 0 {
		return nil
	}
	return c.sendLocked(len(c.pending))
}

func (c *conn) stopFlushTimerLocked() {
	if c.flushTimer != nil {
		c.flushTimer.Stop()
		c.flushTimer = nil
		c.flushGen++
	}
}

// sendLocked takes the first n pending bytes as the next write of this
// direction. It posts them in the background once the relay orders writes,
// waiting only for a free slot, and in the foreground otherwise.
func (c *conn) sendLocked(n int) error {
	var slab *upSlab
	var data []byte
	if n == writeBatchBytes {
		slab = acquireUpSlab()
		data = slab.buf[:writeBatchBytes:writeBatchBytes]
		copy(data, c.pending[:n])
	} else {
		data = make([]byte, n)
		copy(data, c.pending[:n])
	}
	if n == len(c.pending) {
		if cap(c.pending) > maxRetainedPending {
			c.pending = nil
		} else {
			c.pending = c.pending[:0]
		}
	} else {
		copy(c.pending, c.pending[n:])
		c.pending = c.pending[:len(c.pending)-n]
	}
	return c.sendSlabLocked(slab, data)
}

// sendSlabLocked dispatches data (optionally backed by a pooled 1 MiB slab) as
// the next sequenced upload, releasing our reference to slab once post returns.
func (c *conn) sendSlabLocked(slab *upSlab, data []byte) error {
	c.upSeq++
	seq := c.upSeq
	if !c.upOrdered.Load() {
		defer slab.release()
		if err := c.post(seq, slab, data); err != nil {
			c.fail(err)
			return err
		}
		return nil
	}
	c.upSlots <- struct{}{}
	c.upWG.Add(1)
	go func() {
		defer c.upWG.Done()
		defer func() { <-c.upSlots }()
		defer slab.release()
		if err := c.post(seq, slab, data); err != nil {
			c.fail(err)
		}
	}()
	return nil
}

// post delivers one write. Every write names its sequence, which a relay that
// does not order writes ignores; retries happen only against one that does.
func (c *conn) post(seq uint64, slab *upSlab, data []byte) error {
	rawURL := c.upURL(seq)
	var lastErr error
	nextLane := 1
	for attempt := 1; attempt <= upAttempts; attempt++ {
		if attempt > 1 {
			if !c.upOrdered.Load() {
				break
			}
			// Close() cancels closeCtx to halt download prefetches before
			// waiting on upWG so accepted writes still flush; do not abort
			// an in-flight upload retry on closeCtx.
			<-c.clock.After(time.Duration(attempt-1) * upRetryDelay)
		}
		var req *http.Request
		var err error
		if slab != nil {
			req, err = http.NewRequest("POST", rawURL, nil)
			if err != nil {
				return err
			}
			slab.retain()
			var body *upBody
			if attempt == 1 {
				body = &slab.firstBody
				body.closed.Store(false)
			} else {
				body = &upBody{slab: slab}
			}
			body.r.Reset(data)
			req.Body = body
			req.ContentLength = int64(len(data))
			req.GetBody = slab.getBody
		} else {
			req, err = http.NewRequest("POST", rawURL, bytes.NewReader(data))
			if err != nil {
				return err
			}
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		admission.SetBearer(req, c.token)
		ordered := c.upOrdered.Load()
		// Small requests share the already warm HTTP/2 lane, even when the
		// handshake and command pipeline puts several of them in flight.
		// Only full upload batches justify opening another relay connection,
		// and they never share that lane (see laneCount).
		striped := ordered && len(data) == writeBatchBytes
		lane := 0
		if striped {
			lane = c.acquireLane(0, nextLane)
		} else {
			c.reserveLaneZero(0)
		}
		client := c.laneClient(lane)
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			c.closeFailedLane(lane)
			c.releaseLane(0, lane)
			nextLane = nextBulkLane(lane)
			continue
		}
		if resp.Header.Get(UpSeqCapabilityHeader) == "1" {
			c.upOrdered.Store(true)
		}
		_, bodyErr := io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		c.releaseLane(0, lane)
		if bodyErr != nil {
			lastErr = bodyErr
			c.closeFailedLane(lane)
			nextLane = nextBulkLane(lane)
			continue
		}
		switch {
		case resp.StatusCode == http.StatusOK:
			return nil
		case resp.StatusCode >= 500:
			lastErr = fmt.Errorf("up chunk: relay returned %d", resp.StatusCode)
			c.closeFailedLane(lane)
			nextLane = nextBulkLane(lane)
			continue
		default:
			// 4xx is the relay refusing the write, not the carrier losing it.
			return fmt.Errorf("up chunk: relay returned %d", resp.StatusCode)
		}
	}
	return lastErr
}

func (c *conn) fail(err error) {
	c.errM.Lock()
	defer c.errM.Unlock()
	if c.writeErr == nil {
		c.writeErr = err
	}
}

func (c *conn) uploadErr() error {
	c.errM.Lock()
	defer c.errM.Unlock()
	return c.writeErr
}

func (c *conn) isClosed() bool {
	c.writeM.Lock()
	defer c.writeM.Unlock()
	return c.closed
}

func (c *conn) Close() error {
	c.writeM.Lock()
	if c.closed {
		c.writeM.Unlock()
		return nil
	}
	c.stopFlushTimerLocked()
	var tail []byte
	var tailSeq uint64
	if c.uploadErr() == nil && len(c.pending) > 0 {
		if c.upOrdered.Load() {
			// An ordering relay takes the last bytes with the close itself.
			tail = append([]byte(nil), c.pending...)
			c.pending = nil
			c.upSeq++
			tailSeq = c.upSeq
		} else {
			c.sendLocked(len(c.pending))
		}
	}
	c.pending = nil
	c.closed = true
	c.writeM.Unlock()
	c.closeCancel()
	// A Read may have passed its closed check and still be starting a batch.
	// Waiting for readM makes every prefetchWG.Add happen before Wait.
	c.readM.Lock()
	c.readM.Unlock()
	c.prefetchWG.Wait()
	// All prefetch goroutines have exited; drain any buffered download slabs
	// held by an active batch or an undrained leftover chunk.
	c.readM.Lock()
	c.stopBatch()
	if c.leftoverSlab != nil {
		releaseDownSlab(c.leftoverSlab)
		c.leftoverSlab = nil
	}
	c.leftover = nil
	c.readM.Unlock()
	// The last writes must land before the close, or the relay would end the
	// session with the tail of the stream still in flight.
	c.upWG.Wait()
	if c.uploadErr() != nil {
		// An earlier upload failed, so sending tail behind a sequence gap can
		// make /h/close reject the upload (503) and skip freeing our side's
		// queue; close cleanly without tail so the relay releases the session.
		tail = nil
		tailSeq = 0
	}
	var closeBody io.Reader = http.NoBody
	if len(tail) > 0 {
		closeBody = bytes.NewReader(tail)
	}
	req, _ := http.NewRequest("POST", c.closeURLWithSeq(tailSeq), closeBody)
	if req != nil {
		admission.SetBearer(req, c.token)
		resp, err := c.hc.Do(req)
		switch {
		case err != nil && tail != nil:
			c.fail(err)
		case err == nil:
			if resp.StatusCode != http.StatusOK && tail != nil {
				c.fail(fmt.Errorf("close with final bytes: relay returned %d", resp.StatusCode))
			}
			resp.Body.Close()
		}
	}
	return c.uploadErr()
}

type addr struct{ s string }

func (a addr) Network() string { return "httpconn" }
func (a addr) String() string  { return a.s }

func (c *conn) LocalAddr() net.Addr  { return addr{"httpconn-local"} }
func (c *conn) RemoteAddr() net.Addr { return addr{c.base} }

// Deadlines are no-ops: requests carry their own client timeout and handshake
// cancellation is driven by Close.
func (c *conn) SetDeadline(t time.Time) error      { return nil }
func (c *conn) SetReadDeadline(t time.Time) error  { return nil }
func (c *conn) SetWriteDeadline(t time.Time) error { return nil }
