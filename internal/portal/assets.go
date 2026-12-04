package portal

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"sort"
	"strings"
)

var (
	assetVersion string
	indexPage    []byte
	manifestPage []byte
)

func init() {
	sum := sha256.New()
	var names []string
	fs.WalkDir(assets, "web", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		names = append(names, p)
		return nil
	})
	sort.Strings(names)
	for _, n := range names {
		if b, err := assets.ReadFile(n); err == nil {
			sum.Write([]byte(n))
			sum.Write(b)
		}
	}
	assetVersion = hex.EncodeToString(sum.Sum(nil))[:10]

	b, _ := assets.ReadFile("web/index.html")
	indexPage = []byte(strings.ReplaceAll(string(b), "__V__", assetVersion))
	b, _ = assets.ReadFile("web/manifest.webmanifest")
	manifestPage = []byte(strings.ReplaceAll(string(b), "__V__", assetVersion))
}

func (s *Server) handleManifest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/manifest+json")
	w.Header().Set("Cache-Control", "no-cache")
	w.Write(manifestPage)
}

// handleAsset serves unauthenticated static assets under web/ (never HTML or manifest templates).
func (s *Server) handleAsset(w http.ResponseWriter, r *http.Request) {
	name := path.Clean("/" + strings.TrimPrefix(r.URL.Path, "/assets/"))[1:]
	if name == "" || strings.HasPrefix(name, "..") || strings.HasSuffix(name, ".html") || strings.HasSuffix(name, ".webmanifest") {
		http.NotFound(w, r)
		return
	}
	b, err := assets.ReadFile("web/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	if ct := mime.TypeByExtension(path.Ext(name)); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if strings.HasPrefix(name, "fonts/") || r.URL.Query().Get("v") == assetVersion {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("ETag", `"`+assetVersion+`"`)
		if strings.Contains(r.Header.Get("If-None-Match"), assetVersion) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	w.Write(b)
}
