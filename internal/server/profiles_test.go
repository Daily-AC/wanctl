package server

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadProtectedCoversBaseDirAndAllProfiles(t *testing.T) {
	base := t.TempDir()
	t.Setenv("WANCTL_CONFIG_DIR", base)
	t.Setenv("WANCTL_PROFILE", "work")

	defToken := filepath.Join(base, "token")
	otherDir := filepath.Join(base, "profiles", "other")
	otherToken := filepath.Join(otherDir, "token")
	workDir := filepath.Join(base, "profiles", "work")
	workToken := filepath.Join(workDir, "token")
	for _, dir := range []string{otherDir, workDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{defToken, otherToken, workToken} {
		if err := os.WriteFile(p, []byte("secret\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for _, p := range []string{defToken, otherToken, workToken, filepath.Join(base, "active-profile"), filepath.Join(otherDir, "new.json")} {
		if f, err := openPolicyFile("", p); err == nil {
			f.Close()
			t.Errorf("openPolicyFile(%q) succeeded, want refusal across base and all profiles", p)
		}
		if up, err := newPendingUpload("", p, 0o600); err == nil {
			up.abort()
			t.Errorf("newPendingUpload(%q) succeeded, want refusal across base and all profiles", p)
		}
	}
}
