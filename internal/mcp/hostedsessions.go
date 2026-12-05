package mcp

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/mark3labs/mcp-go/server"
	"wanctl/internal/client"
)

const (
	maxHostedSessions = 2048
	sessionIdle       = 10 * time.Minute
	sessionIDPrefix   = "mcp-session-"
)

var errTooManySessions = errors.New("too many MCP sessions are open on this server; try again in a few minutes")

type transportSession struct{ lastUsed time.Time }

func (s *sessionStore) now() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

func (s *sessionStore) room() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.open) >= maxHostedSessions {
		return errTooManySessions
	}
	return nil
}

func (s *sessionStore) admit(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if o := s.open[id]; o != nil {
		o.lastUsed = s.now()
		return nil
	}
	if len(s.open) >= maxHostedSessions {
		return errTooManySessions
	}
	s.open[id] = &transportSession{lastUsed: s.now()}
	return nil
}

func (s *sessionStore) forget(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.open, id)
}

func (s *sessionStore) sweep() {
	now := s.now()
	var closed []string
	s.mu.Lock()
	for id, o := range s.open {
		if now.Sub(o.lastUsed) > sessionIdle {
			delete(s.open, id)
			closed = append(closed, id)
		}
	}
	var expiredPools []*client.SessionPool
	for id, r := range s.m {
		r.mu.Lock()
		gone := now.Sub(r.lastUsed) > sessionIdle || !now.Before(r.oauthClaim.Expiry())
		var pool *client.SessionPool
		if gone {
			pool = r.pool
			r.pool = nil
		}
		r.mu.Unlock()
		if gone {
			delete(s.m, id)
			if pool != nil {
				expiredPools = append(expiredPools, pool)
			}
		}
	}
	terminate := s.terminate
	s.mu.Unlock()
	for _, pool := range expiredPools {
		pool.Close()
	}
	if terminate != nil {
		for _, id := range closed {
			terminate(id)
		}
	}
}

func (s *sessionStore) gate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		opening := (req.Method == http.MethodPost || req.Method == http.MethodGet) &&
			req.Header.Get(server.HeaderKeySessionID) == ""
		if opening {
			if err := s.room(); err != nil {
				refuseSession(w, err)
				return
			}
		}
		next.ServeHTTP(w, req)
	})
}

func refuseSession(w http.ResponseWriter, err error) {
	writeJSONRPCUnavailable(w, err.Error(), int(time.Minute/time.Second))
}

type sessionIDs struct{ store *sessionStore }

func (a sessionIDs) Generate() string {
	id := sessionIDPrefix + uuid.NewString()
	if a.store.admit(id) != nil {
		return ""
	}
	return id
}

// Validate re-admits well-formed session IDs after restart or idle expiry
// because authentication rides in the OAuth bearer.
func (a sessionIDs) Validate(id string) (bool, error) {
	rest, ok := strings.CutPrefix(id, sessionIDPrefix)
	if !ok {
		return false, errors.New("invalid session id")
	}
	if _, err := uuid.Parse(rest); err != nil {
		return false, errors.New("invalid session id")
	}
	return false, a.store.admit(id)
}

func (a sessionIDs) Terminate(id string) (bool, error) {
	a.store.forget(id)
	return false, nil
}

func terminateVia(h http.Handler) func(id string) {
	return func(id string) {
		req, err := http.NewRequest(http.MethodDelete, "/", nil)
		if err != nil {
			return
		}
		req.Header.Set(server.HeaderKeySessionID, id)
		h.ServeHTTP(discardResponse{header: http.Header{}}, req)
	}
}

type discardResponse struct{ header http.Header }

func (d discardResponse) Header() http.Header         { return d.header }
func (d discardResponse) Write(b []byte) (int, error) { return len(b), nil }
func (d discardResponse) WriteHeader(int)             {}
