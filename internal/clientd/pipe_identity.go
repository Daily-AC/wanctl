package clientd

import (
	"crypto/ed25519"
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"strings"

	"wanctl/internal/localuser"
	"wanctl/internal/release"
)

const desktopImageDomain = "wanctl/desktop/windows/v1\x00"

// The additional identity is only valid in the client-to-server direction.
// Test the selection and signature rules on every host OS. The Windows
// caller also pins the file without write/delete sharing through the PID
// recheck and rejects reparse points and extra links on that handle.
func signedPipeSibling(server bool, own, actual string, image *os.File, trusted string) bool {
	if !server || !strings.EqualFold(filepath.Base(own), "wanctl.exe") || filepath.Clean(actual) != actual {
		return false
	}
	dir, err := localuser.CanonicalDir(filepath.Dir(own))
	if err != nil {
		return false
	}
	expected := filepath.Join(dir, "wanctl-desktop.exe")
	if !strings.EqualFold(actual, expected) {
		return false
	}
	want, err := os.Lstat(expected)
	if err != nil || !want.Mode().IsRegular() || want.Size() <= 0 || want.Size() > release.MaxArtifactSize {
		return false
	}
	got, err := image.Stat()
	if err != nil || !os.SameFile(want, got) {
		return false
	}
	keys, err := release.ParseTrustedKeys(trusted)
	if err != nil {
		return false
	}
	path := expected + ".sig"
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() != ed25519.SignatureSize {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	open, err := f.Stat()
	if err != nil || !os.SameFile(st, open) {
		return false
	}
	sig, err := io.ReadAll(io.LimitReader(f, ed25519.SignatureSize+1))
	if err != nil || len(sig) != ed25519.SignatureSize {
		return false
	}
	h := sha256.New()
	n, err := io.Copy(h, io.NewSectionReader(image, 0, want.Size()+1))
	if err != nil || n != want.Size() {
		return false
	}
	message := h.Sum([]byte(desktopImageDomain))
	for _, key := range keys {
		if ed25519.Verify(key, message, sig) {
			return true
		}
	}
	return false
}
