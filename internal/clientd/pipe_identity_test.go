package clientd

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"wanctl/internal/localuser"
)

func TestPipeDesktopRequiresExactSignedSibling(t *testing.T) {
	dir, err := localuser.CanonicalDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	own := filepath.Join(dir, "wanctl.exe")
	path := filepath.Join(dir, "wanctl-desktop.exe")
	other := filepath.Join(dir, "unrelated.exe")
	data := []byte("synthetic packaged desktop")
	write := func(name string, b []byte) {
		t.Helper()
		if err := os.WriteFile(name, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(path, data)
	write(other, data)
	key, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	trusted := base64.StdEncoding.EncodeToString(key)
	hash := sha256.Sum256(data)
	check := func(server bool, self, actual, opened, keys string) bool {
		t.Helper()
		f, err := os.Open(opened)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		return signedPipeSibling(server, self, actual, f, keys)
	}
	if check(true, own, path, path, trusted) {
		t.Fatal("accepted unsigned image")
	}
	write(path+".sig", ed25519.Sign(priv, hash[:]))
	if check(true, own, path, path, trusted) {
		t.Fatal("accepted wrong signature domain")
	}
	write(path+".sig", ed25519.Sign(priv, append([]byte(desktopImageDomain), hash[:]...)))
	if !check(true, own, path, path, trusted) {
		t.Fatal("rejected signed desktop")
	}
	if check(false, own, path, path, trusted) || check(true, other, path, path, trusted) || check(true, own, path, other, trusted) ||
		check(true, own, other, path, trusted) || check(true, own, path, path, "") || check(true, own, filepath.Join(t.TempDir(), filepath.Base(path)), path, trusted) {
		t.Fatal("accepted wrong direction, signer, sibling or file identity")
	}
	write(path, append([]byte("x"), data[1:]...))
	if check(true, own, path, path, trusted) {
		t.Fatal("accepted modified image")
	}
}
