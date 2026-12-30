package capture

import "encoding/binary"

// MFT_CATEGORY_VIDEO_ENCODER in native GUID layout. The three integer
// fields are little endian. The final eight bytes keep their declared order.
func videoEncoderCategory() [2]uint64 {
	tail := [8]byte{0xbd, 0xee, 0xd6, 0x47, 0xd7, 0xbd, 0xe4, 0x2a}
	return [2]uint64{0xf79eac7d | 0xe545<<32 | 0x4387<<48, binary.LittleEndian.Uint64(tail[:])}
}
