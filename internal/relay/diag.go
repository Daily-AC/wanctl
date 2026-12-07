package relay

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
)

const (
	diagMaxBytes         int64 = 2 << 20   // 2 MiB
	diagDefaultDownBytes int64 = 512 << 10 // 512 KiB
)

var diagPattern = func() []byte {
	const size = 32 << 10
	buf := make([]byte, size)
	// Deterministic non-repeating-short-cycle bytes so proxies/compression do not skew probe throughput.
	var x uint32 = 0x9e3779b9
	for i := range buf {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		buf[i] = byte(x >> 24)
	}
	return buf
}()

func (r *Relay) registerDiag(mux *http.ServeMux) {
	mux.HandleFunc("/diag/up", r.handleDiagUp)
	mux.HandleFunc("/diag/down", r.handleDiagDown)
}

func (r *Relay) handleDiagUp(w http.ResponseWriter, req *http.Request) {
	if _, ok := r.auth(w, req); !ok {
		writeErrorToken(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if !requireMethod(w, req, http.MethodPost) {
		return
	}
	n, err := io.Copy(io.Discard, io.LimitReader(req.Body, diagMaxBytes+1))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "read error", http.StatusBadRequest)
		return
	}
	if n > diagMaxBytes {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}
	writeJSONNoStore(w, map[string]int64{"bytes": n})
}

func (r *Relay) handleDiagDown(w http.ResponseWriter, req *http.Request) {
	if _, ok := r.auth(w, req); !ok {
		writeErrorToken(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if !requireMethod(w, req, http.MethodGet) {
		return
	}
	n := diagDefaultDownBytes
	if raw := strings.TrimSpace(req.URL.Query().Get("bytes")); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			http.Error(w, "invalid bytes", http.StatusBadRequest)
			return
		}
		n = parsed
		if n < 1 {
			n = 1
		}
		if n > diagMaxBytes {
			n = diagMaxBytes
		}
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
	for rem := n; rem > 0; {
		chunk := diagPattern
		if int64(len(chunk)) > rem {
			chunk = chunk[:rem]
		}
		written, err := w.Write(chunk)
		if err != nil || written <= 0 {
			return
		}
		rem -= int64(written)
	}
}
