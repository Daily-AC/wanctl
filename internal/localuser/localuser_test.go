package localuser

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestPrivateRootAndFile(t *testing.T) {
	if !Ordinary() {
		t.Skip("requires ordinary user")
	}
	base := t.TempDir()
	name := filepath.Join(base, "state")
	if _, err := PrivateDir(name, false); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("lookup created missing directory")
	}
	root, err := PrivateDir(name, true)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := root.WriteFile("data", []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := OpenFile(root, "data", os.O_RDONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	for _, bad := range []string{"../data", "..", ".", "dir/data", filepath.Join(base, "data")} {
		if _, err := OpenFile(root, bad, os.O_RDONLY, 0600); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink(name, filepath.Join(base, "alias")); err != nil {
			t.Fatal(err)
		}
		if _, err := PrivateDir(filepath.Join(base, "alias", "child"), true); err == nil {
			t.Fatal("accepted linked parent")
		}
		if err := root.Link("data", "alias"); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenFile(root, "data", os.O_RDONLY, 0600); err == nil {
			t.Fatal("opened hard link")
		}
	}
}

func TestRejectRelativeAndPrivileged(t *testing.T) {
	if _, err := CanonicalDir("."); err == nil {
		t.Fatal("accepted relative directory")
	}
	if os.Geteuid() == 0 && Ordinary() {
		t.Fatal("root counted as ordinary")
	}
}
