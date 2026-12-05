// Package dist serves offline-signed release artifacts, localized bootstrap
// installers, and the relay SKILL.md document.
package dist

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"wanctl/internal/clientip"
	"wanctl/internal/relay/httpkit"
	wanrelease "wanctl/internal/release"
)

const (
	shellRelaySelf      = `RELAY_SELF=""`
	powershellRelaySelf = `$relaySelf = ''`

	// Per-client cap prevents slow readers from one address exhausting global slots (SEC-F-07).
	MaxDownloads          = 64
	MaxDownloadsPerClient = 4
)

var (
	ErrArtifactUnavailable = errors.New("signed artifact unavailable")
	ErrArtifactChanged     = errors.New("signed artifact changed; restart relay to re-verify")
)

// SlotLimiter bounds concurrent artifact downloads globally and per client.
type SlotLimiter interface {
	Acquire(client string) bool
	Release(client string)
}

// DownloadSlots is the default in-memory SlotLimiter.
type DownloadSlots struct {
	mu       sync.Mutex
	total    int
	byClient map[string]int
}

func (s *DownloadSlots) Acquire(client string) bool {
	return AcquireSlot(&s.mu, &s.total, &s.byClient, client)
}

func (s *DownloadSlots) Release(client string) {
	ReleaseSlot(&s.mu, &s.total, &s.byClient, client)
}

// AcquireSlot increments global and per-client download counters when under cap.
func AcquireSlot(mu *sync.Mutex, total *int, byClient *map[string]int, client string) bool {
	mu.Lock()
	defer mu.Unlock()
	if *total >= MaxDownloads || (*byClient)[client] >= MaxDownloadsPerClient {
		return false
	}
	if *byClient == nil {
		*byClient = map[string]int{}
	}
	*total++
	(*byClient)[client]++
	return true
}

// ReleaseSlot decrements global and per-client download counters.
func ReleaseSlot(mu *sync.Mutex, total *int, byClient *map[string]int, client string) {
	mu.Lock()
	defer mu.Unlock()
	*total--
	if (*byClient)[client]--; (*byClient)[client] <= 0 {
		delete(*byClient, client)
	}
}

type verifiedArtifact struct {
	wanrelease.Artifact
	file os.FileInfo
}

// Handler serves artifacts verified at startup against a signed manifest.
// Any on-disk drift causes requests to fail closed with HTTP 503 until restart.
type Handler struct {
	version         string
	dir             string
	manifestRaw     []byte
	signatureRaw    []byte
	rsaSignatureRaw []byte
	artifacts       map[string]verifiedArtifact
	Slots           SlotLimiter
}

// Version returns the verified release manifest version string.
func (h *Handler) Version() string { return h.version }

// NewHandler verifies the manifest, signature, and every listed artifact in dir.
func NewHandler(dir string) (*Handler, error) {
	manifestRaw, err := os.ReadFile(filepath.Join(dir, wanrelease.ManifestName))
	if err != nil {
		return nil, fmt.Errorf("read manifest: %w", err)
	}
	signatureRaw, err := os.ReadFile(filepath.Join(dir, wanrelease.SignatureName))
	if err != nil {
		return nil, fmt.Errorf("read manifest signature: %w", err)
	}
	manifest, err := wanrelease.VerifyManifest(manifestRaw, signatureRaw, wanrelease.TrustedPublicKeys)
	if err != nil {
		return nil, fmt.Errorf("verify manifest: %w", err)
	}
	artifacts := make(map[string]verifiedArtifact, len(manifest.Artifacts))
	for _, artifact := range manifest.Artifacts {
		file, err := verifyArtifactFile(dir, artifact)
		if err != nil {
			return nil, fmt.Errorf("verify signed artifact %q: %w", artifact.Name, err)
		}
		artifacts[artifact.Name] = verifiedArtifact{Artifact: artifact, file: file}
	}
	// RSA signature is required by shell/PowerShell installers (no Ed25519 in LibreSSL/PS 5.1).
	rsaSignatureRaw, err := os.ReadFile(filepath.Join(dir, wanrelease.RSASignatureName))
	if err != nil {
		fmt.Fprintf(os.Stderr, "wanctl relay: %s is missing; the one-line installers will not work: %v\n",
			wanrelease.RSASignatureName, err)
		rsaSignatureRaw = nil
	}
	return &Handler{
		version:         manifest.Version,
		dir:             dir,
		manifestRaw:     manifestRaw,
		signatureRaw:    signatureRaw,
		rsaSignatureRaw: rsaSignatureRaw,
		artifacts:       artifacts,
		Slots:           &DownloadSlots{},
	}, nil
}

func verifyArtifactFile(dir string, artifact wanrelease.Artifact) (os.FileInfo, error) {
	f, err := os.Open(filepath.Join(dir, artifact.Name))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if err := wanrelease.VerifyArtifact(f, io.Discard, artifact); err != nil {
		return nil, err
	}
	return info, nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if !httpkit.RequireMethod(w, req, http.MethodGet, http.MethodHead) {
		return
	}
	// Refuse serving if the release directory changed on disk; restart to re-verify.
	manifestNow, manifestErr := os.ReadFile(filepath.Join(h.dir, wanrelease.ManifestName))
	signatureNow, signatureErr := os.ReadFile(filepath.Join(h.dir, wanrelease.SignatureName))
	if manifestErr != nil || signatureErr != nil || !bytes.Equal(manifestNow, h.manifestRaw) || !bytes.Equal(signatureNow, h.signatureRaw) {
		http.Error(w, "signed release changed; restart relay to re-verify", http.StatusServiceUnavailable)
		return
	}
	if h.rsaSignatureRaw != nil {
		rsaNow, rsaErr := os.ReadFile(filepath.Join(h.dir, wanrelease.RSASignatureName))
		if rsaErr != nil || !bytes.Equal(rsaNow, h.rsaSignatureRaw) {
			http.Error(w, "signed release changed; restart relay to re-verify", http.StatusServiceUnavailable)
			return
		}
	}
	name := req.URL.Path
	w.Header().Set("X-Content-Type-Options", "nosniff")
	switch name {
	case wanrelease.ManifestName:
		http.ServeContent(w, req, name, time.Time{}, bytes.NewReader(h.manifestRaw))
		return
	case wanrelease.SignatureName:
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(w, req, name, time.Time{}, bytes.NewReader(h.signatureRaw))
		return
	case wanrelease.RSASignatureName:
		if h.rsaSignatureRaw == nil {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(w, req, name, time.Time{}, bytes.NewReader(h.rsaSignatureRaw))
		return
	}
	artifact, ok := h.artifacts[name]
	if !ok || filepath.Base(name) != name {
		http.NotFound(w, req)
		return
	}
	client := clientip.Key(req)
	if !h.Slots.Acquire(client) {
		w.Header().Set("Retry-After", "30")
		http.Error(w, "too many downloads in progress; try again shortly", http.StatusServiceUnavailable)
		return
	}
	defer h.Slots.Release(client)
	f, err := h.openVerified(artifact)
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	http.ServeContent(w, req, name, time.Time{}, f)
}

// openVerified confirms file identity/size/mtime matches what was hashed at startup.
func (h *Handler) openVerified(artifact verifiedArtifact) (*os.File, error) {
	f, err := os.Open(filepath.Join(h.dir, artifact.Name))
	if err != nil {
		return nil, ErrArtifactUnavailable
	}
	info, err := f.Stat()
	if err != nil || !os.SameFile(info, artifact.file) || info.Size() != artifact.Size ||
		!info.ModTime().Equal(artifact.file.ModTime()) {
		f.Close()
		return nil, ErrArtifactChanged
	}
	return f, nil
}

// InstallerOrigin returns WANCTL_PUBLIC_ORIGIN (never request headers) when it
// is safe to splice into shell and PowerShell scripts.
func InstallerOrigin() string {
	origin := httpkit.PublicOrigin()
	if origin == "" || strings.ContainsAny(origin, "'\"`$\\ \t\r\n;|&<>()") {
		return ""
	}
	return origin
}

// LocalizeInstaller rewrites the RELAY_SELF placeholder in install.sh/install.ps1.
func LocalizeInstaller(body []byte, name, origin string) []byte {
	if origin == "" {
		return body
	}
	switch name {
	case "install.sh":
		return bytes.Replace(body, []byte(shellRelaySelf), []byte(`RELAY_SELF="`+origin+`"`), 1)
	case "install.ps1":
		return bytes.Replace(body, []byte(powershellRelaySelf), []byte(`$relaySelf = '`+origin+`'`), 1)
	}
	return body
}

// InstallerHandler serves the localized bootstrap installer.
// TRUST LIMITATION: installers are not covered by the signed manifest; prefer
// the independently hosted release page or verify SHA-256 out-of-band.
func InstallerHandler(dir, name, contentType, origin string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if !httpkit.RequireMethod(w, req, http.MethodGet, http.MethodHead) {
			return
		}
		body, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			http.Error(w, "installer unavailable", http.StatusServiceUnavailable)
			return
		}
		body = LocalizeInstaller(body, name, origin)
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "public, max-age=300")
		http.ServeContent(w, req, name, time.Time{}, bytes.NewReader(body))
	}
}

// ServeSkills serves skillMD with @WANCTL_RELAY@ substituted from WANCTL_PUBLIC_ORIGIN.
func ServeSkills(w http.ResponseWriter, skillMD []byte) {
	origin := strings.TrimRight(os.Getenv("WANCTL_PUBLIC_ORIGIN"), "/")
	if origin == "" {
		// Never derive the relay URL from untrusted Host/X-Forwarded-Proto headers.
		http.Error(w, "WANCTL_PUBLIC_ORIGIN is required to serve /skills", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Content-Disposition", `inline; filename="SKILL.md"`)
	w.Header().Set("Cache-Control", "public, max-age=300")
	_, _ = w.Write(bytes.ReplaceAll(skillMD, []byte("@WANCTL_RELAY@"), []byte(origin)))
}
