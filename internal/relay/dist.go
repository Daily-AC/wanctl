package relay

import (
	_ "embed"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"

	"wanctl/internal/relay/dist"
)

//go:embed skill.md
var skillMD []byte

const (
	maxDownloads          = dist.MaxDownloads
	maxDownloadsPerClient = dist.MaxDownloadsPerClient
)

type downloadSlots struct {
	mu       sync.Mutex
	total    int
	byClient map[string]int
}

func (s *downloadSlots) Acquire(client string) bool {
	return dist.AcquireSlot(&s.mu, &s.total, &s.byClient, client)
}

func (s *downloadSlots) Release(client string) {
	dist.ReleaseSlot(&s.mu, &s.total, &s.byClient, client)
}

type signedDistHandler struct {
	*dist.Handler
	downloads downloadSlots
}

func newSignedDistHandler(dir string) (http.Handler, error) {
	h, err := dist.NewHandler(dir)
	if err != nil {
		return nil, err
	}
	sh := &signedDistHandler{Handler: h}
	h.Slots = &sh.downloads
	return sh, nil
}

// registerDist serves only artifacts named by a valid offline-signed release
// manifest; any missing/invalid signature or artifact disables /dl/.
func (r *Relay) registerDist(mux *http.ServeMux) {
	dir := os.Getenv("WANCTL_DIST_DIR")
	if dir == "" {
		dir = "/dist"
	}
	handler, err := newSignedDistHandler(dir)
	if err != nil {
		handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "signed release distribution unavailable", http.StatusServiceUnavailable)
		})
		fmt.Fprintf(os.Stderr, "wanctl relay: release distribution disabled: %v\n", err)
	}
	if signed, ok := handler.(*signedDistHandler); ok && !strings.Contains(signed.Version(), "-beta.") {
		r.latestStable = signed.Version()
	}
	mux.Handle("/dl/", http.StripPrefix("/dl/", handler))
	origin := installerOrigin()
	if origin == "" && os.Getenv("WANCTL_PUBLIC_ORIGIN") != "" {
		fmt.Fprintf(os.Stderr, "wanctl relay: WANCTL_PUBLIC_ORIGIN is not a plain http(s) origin; "+
			"served installers will keep pointing at the release page they were built for\n")
	}
	mux.HandleFunc("/install.sh", installerHandler(dir, "install.sh", "text/x-shellscript; charset=utf-8", origin))
	mux.HandleFunc("/install.ps1", installerHandler(dir, "install.ps1", "text/plain; charset=utf-8", origin))
	mux.HandleFunc("/skills", r.handleSkills)
}

func installerOrigin() string { return dist.InstallerOrigin() }
func localizeInstaller(body []byte, name, origin string) []byte {
	return dist.LocalizeInstaller(body, name, origin)
}
func installerHandler(dir, name, contentType, origin string) http.HandlerFunc {
	return dist.InstallerHandler(dir, name, contentType, origin)
}
func (r *Relay) handleSkills(w http.ResponseWriter, _ *http.Request) {
	dist.ServeSkills(w, skillMD)
}
