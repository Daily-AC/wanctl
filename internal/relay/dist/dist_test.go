package dist

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestDownloadSlotsCaps(t *testing.T) {
	var s DownloadSlots
	for i := range MaxDownloadsPerClient {
		if !s.Acquire("c1") {
			t.Fatalf("acquire %d rejected", i)
		}
	}
	if s.Acquire("c1") {
		t.Fatal("exceeded per-client cap")
	}
	for i := 1; s.total < MaxDownloads; i++ {
		if !s.Acquire(fmt.Sprintf("other-%d", i)) {
			t.Fatalf("acquire other-%d rejected at total=%d", i, s.total)
		}
	}
	if s.Acquire("overflow") {
		t.Fatal("exceeded global cap")
	}
	s.Release("c1")
	if !s.Acquire("c1") {
		t.Fatal("slot not reclaimed after release")
	}
}

func TestInstallerLocalizationAndSkills(t *testing.T) {
	t.Setenv("WANCTL_PUBLIC_ORIGIN", "https://relay.example.com/")
	if got := InstallerOrigin(); got != "https://relay.example.com" {
		t.Fatalf("InstallerOrigin = %q", got)
	}
	t.Setenv("WANCTL_PUBLIC_ORIGIN", "https://bad.example.com/$(whoami)")
	if got := InstallerOrigin(); got != "" {
		t.Fatalf("unsafe origin accepted: %q", got)
	}

	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "install.sh"), []byte("RELAY_SELF=\"\"\necho ok\n"), 0o644)
	rec := httptest.NewRecorder()
	InstallerHandler(dir, "install.sh", "text/x-shellscript", "https://r.test")(rec, httptest.NewRequest(http.MethodGet, "/install.sh", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "RELAY_SELF=\"https://r.test\"\necho ok\n" {
		t.Fatalf("installer = %d %q", rec.Code, rec.Body.String())
	}

	t.Setenv("WANCTL_PUBLIC_ORIGIN", "")
	rec = httptest.NewRecorder()
	ServeSkills(rec, []byte("url=@WANCTL_RELAY@"))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("skills without origin = %d", rec.Code)
	}
	t.Setenv("WANCTL_PUBLIC_ORIGIN", "https://r.test/")
	rec = httptest.NewRecorder()
	ServeSkills(rec, []byte("url=@WANCTL_RELAY@"))
	if rec.Code != http.StatusOK || rec.Body.String() != "url=https://r.test" {
		t.Fatalf("skills = %d %q", rec.Code, rec.Body.String())
	}
}
