// Package adb implements the Android Debug Bridge wire protocol for loopback
// shell execution (AOSP packages/modules/adb/protocol.txt, ADR 0004).
package adb

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

type command uint32

func cmd(s string) command {
	if len(s) != 4 {
		panic("adb: command tag must be 4 bytes")
	}
	return command(binary.LittleEndian.Uint32([]byte(s)))
}

var (
	cmdCnxn = cmd("CNXN")
	cmdAuth = cmd("AUTH")
	cmdOpen = cmd("OPEN")
	cmdOkay = cmd("OKAY")
	cmdClse = cmd("CLSE")
	cmdWrte = cmd("WRTE")
	cmdStls = cmd("STLS")
)

func (c command) String() string {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], uint32(c))
	for _, ch := range b {
		if ch < 0x20 || ch > 0x7e {
			return fmt.Sprintf("0x%08x", uint32(c))
		}
	}
	return string(b[:])
}

const (
	authToken     = 1
	authSignature = 2
	authPublicKey = 3

	versionSkipChecksum = 0x01000001 // A_VERSION_SKIP_CHECKSUM
	protocolVersion     = versionSkipChecksum
	maxPayload          = 1024 * 1024
	headerSize          = 24
)

type message struct {
	Command command
	Arg0    uint32
	Arg1    uint32
	Data    []byte
}

func checksum(data []byte) uint32 {
	var sum uint32
	for _, b := range data {
		sum += uint32(b)
	}
	return sum
}

func (m message) write(w io.Writer) error {
	var hdr [headerSize]byte
	binary.LittleEndian.PutUint32(hdr[0:], uint32(m.Command))
	binary.LittleEndian.PutUint32(hdr[4:], m.Arg0)
	binary.LittleEndian.PutUint32(hdr[8:], m.Arg1)
	binary.LittleEndian.PutUint32(hdr[12:], uint32(len(m.Data)))
	binary.LittleEndian.PutUint32(hdr[16:], checksum(m.Data))
	binary.LittleEndian.PutUint32(hdr[20:], uint32(m.Command)^0xffffffff)
	if len(m.Data) == 0 {
		_, err := w.Write(hdr[:])
		return err
	}
	// Send header+payload in one Write so TLS emits a single record like AOSP.
	buf := make([]byte, 0, headerSize+len(m.Data))
	buf = append(buf, hdr[:]...)
	buf = append(buf, m.Data...)
	_, err := w.Write(buf)
	return err
}

var errBadMagic = errors.New("adb: message magic does not match command (stream out of sync)")

// readMessage decodes one message up to limit bytes; adbd >= 0x01000001 sends
// checksum=0 so verifyChecksum is only enabled for older protocol versions.
func readMessage(r io.Reader, limit uint32, verifyChecksum bool) (message, error) {
	var hdr [headerSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return message{}, err
	}
	m := message{
		Command: command(binary.LittleEndian.Uint32(hdr[0:])),
		Arg0:    binary.LittleEndian.Uint32(hdr[4:]),
		Arg1:    binary.LittleEndian.Uint32(hdr[8:]),
	}
	length := binary.LittleEndian.Uint32(hdr[12:])
	want := binary.LittleEndian.Uint32(hdr[16:])
	magic := binary.LittleEndian.Uint32(hdr[20:])
	if magic != uint32(m.Command)^0xffffffff {
		return message{}, errBadMagic
	}
	if length > limit {
		return message{}, fmt.Errorf("adb: %s payload of %d bytes exceeds the %d-byte limit", m.Command, length, limit)
	}
	if length > 0 {
		m.Data = make([]byte, length)
		if _, err := io.ReadFull(r, m.Data); err != nil {
			return message{}, err
		}
		if verifyChecksum {
			if got := checksum(m.Data); got != want {
				return message{}, fmt.Errorf("adb: %s payload checksum %d does not match the header's %d", m.Command, got, want)
			}
		}
	}
	return m, nil
}
