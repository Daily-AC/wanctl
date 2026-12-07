package filecodec

import (
	"bytes"
	"crypto/rand"
	"io"
	"strings"
	"testing"
)

func TestShouldTryExtension(t *testing.T) {
	skip := []string{
		"photo.jpg", "PHOTO.JPEG", "img.Png", "pic.webp", "anim.GIF",
		"shot.heic", "hero.AVIF", "clip.mp4", "vid.MOV", "movie.mkv",
		"film.avi", "song.mp3", "audio.AAC", "voice.ogg", "track.flac",
		"arch.zip", "log.gz", "bundle.tgz", "data.bz2", "pkg.xz",
		"box.7z", "old.rar", "blob.zst", "asset.br", "fast.lz4",
		"doc.pdf", "app.APK", "font.woff2", "mod.WASM",
		`C:\Users\alice\Desktop\photo.JPG`, "/var/tmp/archive.tar.gz",
	}
	for _, name := range skip {
		if ShouldTryExtension(name) {
			t.Errorf("ShouldTryExtension(%q) = true, want false", name)
		}
	}

	allow := []string{
		"notes.txt", "server.log", "payload.json", "dump.sql",
		"source.go", "noext", "file.tar", `C:\logs\app.LOG`,
	}
	for _, name := range allow {
		if !ShouldTryExtension(name) {
			t.Errorf("ShouldTryExtension(%q) = false, want true", name)
		}
	}
}

func TestIsCompressibleSample(t *testing.T) {
	if IsCompressibleSample(bytes.Repeat([]byte("A"), MinProbeBytes-1)) {
		t.Fatal("sample < MinProbeBytes should not be flagged compressible")
	}
	if !IsCompressibleSample(bytes.Repeat([]byte(`{"status":"ok","msg":"hello world"}`+"\n"), 200)) {
		t.Fatal("repetitive JSON sample >= 4096 bytes should be compressible")
	}
	rng := make([]byte, 64<<10)
	if _, err := rand.Read(rng); err != nil {
		t.Fatal(err)
	}
	if IsCompressibleSample(rng) {
		t.Fatal("random bytes should not be flagged compressible")
	}
}

func TestStreamRoundTripAndTrailingCorruption(t *testing.T) {
	raw := []byte(strings.Repeat("wanctl zstd transfer verification payload 0123456789\n", 5000))
	var wire bytes.Buffer
	enc, err := NewEncoder(&wire)
	if err != nil {
		t.Fatalf("NewEncoder: %v", err)
	}
	if _, err := enc.Write(raw); err != nil {
		t.Fatalf("enc.Write: %v", err)
	}
	if err := enc.Close(); err != nil {
		t.Fatalf("enc.Close: %v", err)
	}
	if wire.Len() >= len(raw) {
		t.Fatalf("compressed size %d >= raw %d", wire.Len(), len(raw))
	}

	dec, err := NewDecoder(bytes.NewReader(wire.Bytes()))
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	got, err := io.ReadAll(dec)
	dec.Close()
	if err != nil {
		t.Fatalf("io.ReadAll(dec): %v", err)
	}
	if !bytes.Equal(got, raw) {
		t.Fatalf("round-trip mismatch: got %d bytes, want %d", len(got), len(raw))
	}

	// Trailing garbage after a valid stream must produce an error, not silent EOF.
	corrupt := append(append([]byte(nil), wire.Bytes()...), []byte("TRAILING_GARBAGE")...)
	dec2, err := NewDecoder(bytes.NewReader(corrupt))
	if err != nil {
		t.Fatalf("NewDecoder corrupt: %v", err)
	}
	_, err = io.ReadAll(dec2)
	dec2.Close()
	if err == nil {
		t.Fatal("expected error for trailing garbage after zstd stream, got nil")
	}
}
