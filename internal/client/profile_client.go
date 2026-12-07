package client

import "net/http"

// SetHTTPTransport overrides the HTTP transport used for relay requests on
// this client (used by multi-profile queries to isolate per-profile proxies).
func (c *Client) SetHTTPTransport(rt http.RoundTripper) {
	if c == nil || rt == nil {
		return
	}
	c.httpc = &http.Client{Transport: rt}
}
