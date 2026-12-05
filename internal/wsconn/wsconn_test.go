package wsconn

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestRoundTripBytes(t *testing.T) {
	t.Parallel()
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		go func() {
			<-done
			_ = c.CloseNow()
		}()
		nc := FromAccepted(r.Context(), c)
		buf := make([]byte, 5)
		if _, err := nc.Read(buf); err != nil {
			return
		}
		nc.Write([]byte("PONG:" + string(buf)))
		<-done
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	url := "ws" + strings.TrimPrefix(srv.URL, "http")
	nc, _, err := Dial(ctx, url, nil)
	if err != nil {
		close(done)
		t.Fatalf("dial: %v", err)
	}
	defer func() {
		// Unblock server teardown before nc.Close so NetConn doesn't wait 5s for a close frame.
		close(done)
		srv.CloseClientConnections()
		_ = nc.Close()
	}()
	if _, err := nc.Write([]byte("HELLO")); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, 64)
	n, err := nc.Read(buf)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if got := string(buf[:n]); got != "PONG:HELLO" {
		t.Fatalf("got %q", got)
	}
}
