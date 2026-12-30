package desktop

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"wanctl/internal/protocol"
)

type Job struct {
	Action     string                    `json:"action"`
	Request    protocol.DesktopRequest   `json:"request"`
	Reference  *protocol.DesktopSnapshot `json:"reference,omitempty"`
	Controller string                    `json:"controller"`
}
type Runner func(context.Context, Job) (protocol.DesktopResult, []byte, error)

// Service is embedded in Agent, not a resident desktop process. TryLock avoids
// queueing input behind another controller or behind a stale screenshot.
type Service struct {
	cuMu     sync.Mutex
	cu       map[string]*openCUSession
	cuClosed bool
	cuIdle   time.Duration // zero uses the production ten-minute timeout
	busy     sync.Mutex
	Store    Store

	readMu     sync.Mutex
	readCancel context.CancelFunc
	readDone   chan struct{}
	quiescing  bool
}

func (s *Service) Do(ctx context.Context, peer, label, action, requestID string, req *protocol.DesktopRequest, run Runner) (protocol.DesktopResult, []byte) {
	return s.DoWithApproval(ctx, peer, label, action, requestID, req, nil, run)
}

// DoWithApproval registers a screenshot before it can park in the console.
// Its reservation lasts through the final observation commit and unlock,
// but never through writing the response to a potentially stalled peer.
func (s *Service) DoWithApproval(ctx context.Context, peer, label, action, requestID string, req *protocol.DesktopRequest, approve func(context.Context) bool, run Runner) (protocol.DesktopResult, []byte) {
	res := protocol.DesktopResult{RequestID: requestID, Status: "rejected", FailedIndex: -1}
	fail := func(msg string) (protocol.DesktopResult, []byte) { res.Error = msg; return res, nil }
	if err := ctx.Err(); err != nil {
		return fail("desktop request cancelled before execution")
	}
	if err := Validate(action, req); err != nil {
		return fail(err.Error())
	}
	if action == "act" && (len(requestID) != 32 || !validID(requestID)) {
		return fail("act needs a random 32-digit hexadecimal request_id")
	}
	if action == "screenshot" {
		s.readMu.Lock()
		if s.quiescing || s.readDone != nil {
			s.readMu.Unlock()
			return fail("desktop busy; another call is in progress")
		}
		ctx, s.readCancel = context.WithCancel(ctx)
		s.readDone = make(chan struct{})
		s.readMu.Unlock()
		defer s.finishRead()
	}
	if approve != nil && !approve(ctx) {
		return fail("command denied by device policy")
	}
	if ctx.Err() != nil {
		return fail("desktop request cancelled before execution")
	}
	if !s.busy.TryLock() {
		if action == "act" {
			res.Status = "unknown"
			return fail("state unknown: desktop busy; an earlier call may be partially completed; this request was not queued or replayed")
		}
		return fail("desktop busy; another call is in progress")
	}
	defer s.busy.Unlock()
	job := Job{Action: action, Request: *req, Controller: label}
	if req.ScreenshotID != "" {
		snap, err := s.Store.Get(peer, req.ScreenshotID, action == "act", time.Now())
		if err != nil {
			if strings.HasPrefix(err.Error(), "state unknown") {
				res.Status = "unknown"
			}
			return fail(err.Error())
		}
		job.Reference = &snap
		if req.Region != nil {
			// Region is always relative to the full-desktop image, never nested crops.
			if snap.Source.X != snap.Origin.X || snap.Source.Y != snap.Origin.Y || !isFullSnapshot(snap) {
				return fail("region needs a full-desktop screenshot_id")
			}
			if _, err := CropSource(snap, *req.Region); err != nil {
				return fail(err.Error())
			}
		}
	}
	result, data, err := run(ctx, job)
	if action == "screenshot" {
		// Commit the snapshot under the same lock that begins quiescence.
		// Even a helper that returns success after cancellation cannot put
		// an old index back or send the stale image to the caller.
		s.readMu.Lock()
		defer s.readMu.Unlock()
		if ctx.Err() != nil || s.quiescing {
			return fail("desktop screenshot cancelled")
		}
	}
	res = result
	res.RequestID = requestID
	if err != nil {
		res.Status = "unknown"
		res.Error = "state unknown: desktop helper failed or disconnected; input may be partially completed; do not replay"
		res.Snapshot = nil
		res.ImageBytes = 0
		res.FailedIndex = -1
		return res, nil
	}
	if res.Snapshot != nil {
		snap, err := s.Store.Put(peer, *res.Snapshot, time.Now())
		if err != nil {
			res.Snapshot = nil
			data = nil
			if res.Error == "" {
				res.Error = err.Error()
				res.Status = "partial"
			}
		} else {
			res.Snapshot = &snap
		}
	}
	res.ImageBytes = len(data)
	if len(data) > 0 {
		res.MIME = "image/jpeg"
	}
	return res, data
}
func validID(id string) bool {
	for _, c := range id {
		if !(c >= '0' && c <= '9') && !(c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
func isFullSnapshot(s protocol.DesktopSnapshot) bool {
	right, bottom := s.Origin.X, s.Origin.Y
	for _, m := range s.Monitors {
		right = max(right, m.Rect.X+m.Rect.Width)
		bottom = max(bottom, m.Rect.Y+m.Rect.Height)
	}
	return s.Source.Width == right-s.Origin.X && s.Source.Height == bottom-s.Origin.Y
}

var ErrWindowsOnly = protocol.ErrDesktopWindowsOnly

// Busy lets the agent defer its ordinary self-update until input has stopped.
func (s *Service) Busy() bool {
	if !s.busy.TryLock() {
		return true
	}
	s.busy.Unlock()
	return false
}

func (s *Service) finishRead() {
	s.readMu.Lock()
	defer s.readMu.Unlock()
	s.readCancel()
	close(s.readDone)
	s.readDone, s.readCancel = nil, nil
}

// Quiesce closes admission before cancelling a capture. finishRead runs
// after the native lock is released. An uncooperative helper still fails
// closed at the arbiter's deadline.
func (s *Service) Quiesce(ctx context.Context) error {
	s.readMu.Lock()
	if s.quiescing {
		s.readMu.Unlock()
		return errors.New("desktop cleanup already in progress")
	}
	s.quiescing = true
	done := s.readDone
	if done != nil {
		s.readCancel()
	}
	s.readMu.Unlock()
	defer func() {
		s.readMu.Lock()
		s.quiescing = false
		s.readMu.Unlock()
	}()
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if !s.busy.TryLock() {
		return errors.New("desktop busy during control transfer")
	}
	defer s.busy.Unlock()
	s.Store.mu.Lock()
	clear(s.Store.peers)
	s.Store.mu.Unlock()
	s.CloseIdleOpenCU()
	return ctx.Err()
}
