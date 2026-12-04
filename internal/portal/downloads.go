package portal

import (
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"wanctl/internal/release"
)

// Downloads describes the current release artifacts derived from the relay's manifest.
type Downloads struct {
	Version     string     `json:"version"`
	PublishedAt time.Time  `json:"published_at"`
	Base        string     `json:"base"`
	InstallSh   string     `json:"install_sh"`
	InstallPs1  string     `json:"install_ps1"`
	Artifacts   []Download `json:"artifacts"`
}

type Download struct {
	release.Artifact
	URL string `json:"url"`
}

const downloadsTTL = 30 * time.Second

type downloadsCache struct {
	mu        sync.Mutex
	value     *Downloads
	fetchedAt time.Time
}

func (s *Server) handleDownloads(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.relayURL == "" {
		http.Error(w, "portal not wired", http.StatusServiceUnavailable)
		return
	}

	s.downloads.mu.Lock()
	cached := s.downloads.value
	fresh := cached != nil && time.Since(s.downloads.fetchedAt) < downloadsTTL
	s.downloads.mu.Unlock()
	if fresh {
		writeJSON(w, cached)
		return
	}

	req, _ := http.NewRequestWithContext(r.Context(), http.MethodGet, s.relayURL+"/dl/manifest.json", nil)
	resp, err := s.hc.Do(req)
	if err != nil {
		http.Error(w, "relay unreachable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		http.Error(w, "the relay is not serving a release", http.StatusBadGateway)
		return
	}
	var m release.Manifest
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		http.Error(w, "the relay's release manifest is unreadable", http.StatusBadGateway)
		return
	}

	base := orDefault(s.relayPublic, s.relayURL)
	out := &Downloads{
		Version:     m.Version,
		PublishedAt: m.PublishedAt,
		Base:        base + "/dl/",
		InstallSh:   base + "/install.sh",
		InstallPs1:  base + "/install.ps1",
	}
	for _, a := range m.Artifacts {
		out.Artifacts = append(out.Artifacts, Download{Artifact: a, URL: base + "/dl/" + a.Name})
	}

	s.downloads.mu.Lock()
	s.downloads.value, s.downloads.fetchedAt = out, time.Now()
	s.downloads.mu.Unlock()
	writeJSON(w, out)
}
