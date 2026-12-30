package relayhttp

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"regexp"
	"time"
)

// LANMetricsHeader advertises support for routing.lan_detail. Older ingest
// endpoints strictly reject an entire batch containing an unknown field.
const LANMetricsHeader = "X-Wanctl-LAN-Metrics"

// LANMetricsSupport is scoped to one flush and one destination. Normally the
// authenticated preference read already tells us the ingest capabilities.
type LANMetricsSupport struct {
	checked, supported bool
}

func (s *LANMetricsSupport) Observe(header http.Header) {
	s.checked = true
	s.supported = header.Get(LANMetricsHeader) == "1"
}

// Check is called lazily for batches containing details. An environment opt-in
// skips the preference read, and a satellite must check its own upstream.
func (s *LANMetricsSupport) Check(ctx context.Context, hc *http.Client, endpoint string, auth http.Header) bool {
	if s.checked {
		return s.supported
	}
	s.checked = true
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, endpoint, nil)
	if err != nil {
		return false
	}
	req.Header = auth
	client := *hc
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		s.Observe(resp.Header)
	}
	return s.supported
}

// Post handles a rolling deployment where capability discovery and the
// upload reach different replicas. Retry only an explicit schema rejection,
// using the same deadline and event IDs for both attempts.
func (s *LANMetricsSupport) Post(ctx context.Context, hc *http.Client, endpoint string, auth http.Header, body []byte, legacy func() ([]byte, error)) (*http.Response, error) {
	post := func(raw []byte) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		for k, values := range auth {
			for _, v := range values {
				req.Header.Add(k, v)
			}
		}
		return hc.Do(req)
	}
	resp, err := post(body)
	if err != nil || !s.supported || resp.StatusCode != http.StatusBadRequest || !rejectsLANDetail(resp) {
		return resp, err
	}
	raw, err := legacy()
	if err != nil {
		resp.Body.Close()
		return nil, err
	}
	if bytes.Equal(body, raw) {
		return resp, nil
	}
	resp.Body.Close()
	s.checked, s.supported = true, false
	return post(raw)
}

var unknownLANDetail = regexp.MustCompile(`^(event\[[0-9]+\]: |invalid JSON body: )?(json: )?unknown field "lan_detail"$`)

func rejectsLANDetail(resp *http.Response) bool {
	// Peek so the satellite can forward unrelated failures unchanged. Reject
	// oversized or incomplete bodies, even if they start with a valid prefix.
	const maxErrorBytes = 4 << 10
	if resp.ContentLength > maxErrorBytes {
		return false
	}
	r := bufio.NewReaderSize(resp.Body, maxErrorBytes+1)
	resp.Body = struct {
		io.Reader
		io.Closer
	}{r, resp.Body}
	raw, err := r.Peek(maxErrorBytes + 1)
	return err == io.EOF && unknownLANDetail.Match(bytes.TrimSpace(raw))
}
