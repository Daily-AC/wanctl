package relay

import (
	"bytes"
	_ "embed"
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
	wanrelease "wanctl/internal/release"
)

//go:embed skill.md
var skillMD []byte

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
	if signed, ok := handler.(*signedDistHandler); ok && !strings.Contains(signed.version, "-beta.") {
		r.latestStable = signed.version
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

const (
	shellRelaySelf      = `RELAY_SELF=""`
	powershellRelaySelf = `$relaySelf = ''`
)

// installerOrigin returns WANCTL_PUBLIC_ORIGIN (never request headers) when it
// is safe to splice into shell and PowerShell scripts.
func installerOrigin() string {
	origin := publicOrigin()
	if origin == "" || strings.ContainsAny(origin, "'\"`$\\ \t\r\n;|&<>()") {
		return ""
	}
	return origin
}

func localizeInstaller(body []byte, name, origin string) []byte {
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

func newSignedDistHandler(dir string) (http.Handler, error) {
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
	return &signedDistHandler{
		version: manifest.Version, dir: dir, manifestRaw: manifestRaw, signatureRaw: signatureRaw,
		rsaSignatureRaw: rsaSignatureRaw, artifacts: artifacts,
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

type signedDistHandler struct {
	version         string
	dir             string
	manifestRaw     []byte
	signatureRaw    []byte
	rsaSignatureRaw []byte
	artifacts       map[string]verifiedArtifact
	downloads       downloadSlots
}

type verifiedArtifact struct {
	wanrelease.Artifact
	file os.FileInfo
}

// Per-client cap prevents slow readers from one address exhausting global slots (SEC-F-07).
const (
	maxDownloads          = 64
	maxDownloadsPerClient = 4
)

type downloadSlots struct {
	mu       sync.Mutex
	total    int
	byClient map[string]int
}

func (s *downloadSlots) acquire(client string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.total >= maxDownloads || s.byClient[client] >= maxDownloadsPerClient {
		return false
	}
	if s.byClient == nil {
		s.byClient = map[string]int{}
	}
	s.total++
	s.byClient[client]++
	return true
}

func (s *downloadSlots) release(client string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.total--
	if s.byClient[client]--; s.byClient[client] <= 0 {
		delete(s.byClient, client)
	}
}

func (h *signedDistHandler) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if !requireMethod(w, req, http.MethodGet, http.MethodHead) {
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
	if !h.downloads.acquire(client) {
		w.Header().Set("Retry-After", "30")
		http.Error(w, "too many downloads in progress; try again shortly", http.StatusServiceUnavailable)
		return
	}
	defer h.downloads.release(client)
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

var (
	errArtifactUnavailable = errors.New("signed artifact unavailable")
	errArtifactChanged     = errors.New("signed artifact changed; restart relay to re-verify")
)

// openVerified confirms the file identity/size/mtime matches what was hashed at startup.
func (h *signedDistHandler) openVerified(artifact verifiedArtifact) (*os.File, error) {
	f, err := os.Open(filepath.Join(h.dir, artifact.Name))
	if err != nil {
		return nil, errArtifactUnavailable
	}
	info, err := f.Stat()
	if err != nil || !os.SameFile(info, artifact.file) || info.Size() != artifact.Size ||
		!info.ModTime().Equal(artifact.file.ModTime()) {
		f.Close()
		return nil, errArtifactChanged
	}
	return f, nil
}

// installerHandler serves the localized bootstrap installer.
// TRUST LIMITATION: installers are not covered by the signed manifest; prefer
// the independently hosted release page or verify SHA-256 out-of-band.
func installerHandler(dir, name, contentType, origin string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if !requireMethod(w, req, http.MethodGet, http.MethodHead) {
			return
		}
		body, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			http.Error(w, "installer unavailable", http.StatusServiceUnavailable)
			return
		}
		body = localizeInstaller(body, name, origin)
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "public, max-age=300")
		http.ServeContent(w, req, name, time.Time{}, bytes.NewReader(body))
	}
}

func (r *Relay) handleSkills(w http.ResponseWriter, req *http.Request) {
	origin := strings.TrimRight(os.Getenv("WANCTL_PUBLIC_ORIGIN"), "/")
	if origin == "" {
		// Never derive the relay URL from untrusted Host/X-Forwarded-Proto headers.
		http.Error(w, "WANCTL_PUBLIC_ORIGIN is required to serve /skills", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Content-Disposition", `inline; filename="SKILL.md"`)
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.Write(bytes.ReplaceAll(skillMD, []byte("@WANCTL_RELAY@"), []byte(origin)))
}
