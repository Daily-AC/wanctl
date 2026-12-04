package apppaths

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestConfigDirUsesEnvOverride(t *testing.T) {
	want := filepath.Join(t.TempDir(), "custom-wanctl")
	t.Setenv("WANCTL_CONFIG_DIR", want)
	got, err := ConfigDir()
	if err != nil {
		t.Fatalf("ConfigDir: %v", err)
	}
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	info, err := os.Stat(want)
	if err != nil || !info.IsDir() {
		t.Fatalf("expected created directory %q: info=%v err=%v", want, info, err)
	}
}

func TestAndroidConfigDirFallsBackAcrossCandidates(t *testing.T) {
	var tried []string
	got := AndroidConfigDir(
		func(k string) string {
			if k == "TMPDIR" {
				return "/readonly-tmp"
			}
			return ""
		},
		func() (string, error) { return "/data/app/bin/wanctl", nil },
		func(dir string, _ os.FileMode) error {
			tried = append(tried, dir)
			if dir == "/data/local/tmp/.wanctl" {
				return nil
			}
			return errors.New("read-only")
		},
	)
	if got != "/data/local/tmp/.wanctl" {
		t.Fatalf("got %q, want /data/local/tmp/.wanctl (tried %v)", got, tried)
	}
	if len(tried) != 3 {
		t.Fatalf("expected 3 candidates tried, got %v", tried)
	}
}
