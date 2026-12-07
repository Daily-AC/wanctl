// Package filecodec provides bounded pure-Go zstd streaming codecs and
// compressibility heuristics for wanctl file transfers.
//
// L0 package: zero internal wanctl/* dependencies.
package filecodec

import (
	"io"
	"path/filepath"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"
)

const (
	// EncodingZstd is the wire encoding identifier for zstd-compressed streams.
	EncodingZstd = "zstd"

	// MinProbeBytes is the minimum sample/file size before attempting zstd.
	MinProbeBytes = 4096

	// ProbeChunkBytes is the maximum initial chunk sampled for compressibility.
	ProbeChunkBytes = 64 << 10

	// zstdWindowBytes bounds encoder and decoder memory for 32-bit/MIPS/Android.
	zstdWindowBytes = 256 << 10
)

var precompressedExts = map[string]struct{}{
	".jpg":   {},
	".jpeg":  {},
	".png":   {},
	".webp":  {},
	".gif":   {},
	".heic":  {},
	".avif":  {},
	".mp4":   {},
	".mov":   {},
	".mkv":   {},
	".avi":   {},
	".mp3":   {},
	".aac":   {},
	".ogg":   {},
	".flac":  {},
	".zip":   {},
	".gz":    {},
	".tgz":   {},
	".bz2":   {},
	".xz":    {},
	".7z":    {},
	".rar":   {},
	".zst":   {},
	".br":    {},
	".lz4":   {},
	".pdf":   {},
	".apk":   {},
	".woff2": {},
	".wasm":  {},
}

// ShouldTryExtension reports whether name's extension is worth probing for
// compression (returning false for already-compressed formats, case-insensitively).
func ShouldTryExtension(name string) bool {
	ext := extLower(name)
	_, skip := precompressedExts[ext]
	return !skip
}

func extLower(name string) string {
	// Normalize Windows backslashes so cross-OS remote paths work identically.
	if i := strings.LastIndexByte(name, '\\'); i >= 0 {
		name = name[i+1:]
	}
	return strings.ToLower(filepath.Ext(name))
}

var probeEncoderPool sync.Pool

func acquireProbeEncoder() (*zstd.Encoder, error) {
	if v := probeEncoderPool.Get(); v != nil {
		return v.(*zstd.Encoder), nil
	}
	return zstd.NewWriter(nil,
		zstd.WithEncoderLevel(zstd.SpeedDefault),
		zstd.WithEncoderConcurrency(1),
		zstd.WithWindowSize(zstdWindowBytes),
	)
}

// IsCompressibleSample reports whether sample is at least MinProbeBytes and
// zstd compresses it to strictly less than 92% of its raw length.
func IsCompressibleSample(sample []byte) bool {
	if len(sample) < MinProbeBytes {
		return false
	}
	enc, err := acquireProbeEncoder()
	if err != nil {
		return false
	}
	defer probeEncoderPool.Put(enc)
	compressed := enc.EncodeAll(sample, make([]byte, 0, len(sample)))
	return len(compressed) < len(sample)*92/100
}

// NewEncoder returns a single-goroutine, 256 KiB-window zstd streaming encoder
// safe for 32-bit, MIPS, and Android targets.
func NewEncoder(w io.Writer) (*zstd.Encoder, error) {
	return zstd.NewWriter(w,
		zstd.WithEncoderLevel(zstd.SpeedDefault),
		zstd.WithEncoderConcurrency(1),
		zstd.WithWindowSize(zstdWindowBytes),
	)
}

// NewDecoder returns a single-goroutine, low-memory, 256 KiB-max-window zstd
// streaming decoder safe for 32-bit, MIPS, and Android targets.
func NewDecoder(r io.Reader) (*zstd.Decoder, error) {
	return zstd.NewReader(r,
		zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderLowmem(true),
		zstd.WithDecoderMaxWindow(zstdWindowBytes),
	)
}
