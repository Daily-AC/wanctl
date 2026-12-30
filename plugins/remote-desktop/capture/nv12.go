package capture

// BGRA to studio-range NV12, preserving DXGI row padding and top-down
// orientation. Each 2x2 block shares one interleaved pair of chroma bytes.
func nv12(src []byte, stride, w, h, width, height int) []byte {
	dst := make([]byte, width*height*3/2)
	for y := range height {
		row := src[(y*h/height)*stride:]
		for x := range width {
			off := (x * w / width) * 4
			b, g, r := int(row[off]), int(row[off+1]), int(row[off+2])
			dst[y*width+x] = byte(16 + ((66*r + 129*g + 25*b + 128) >> 8))
			if (x|y)&1 == 0 {
				uv := width*height + y/2*width + x
				dst[uv] = byte(128 + ((-38*r - 74*g + 112*b + 128) >> 8))
				dst[uv+1] = byte(128 + ((112*r - 94*g - 18*b + 128) >> 8))
			}
		}
	}
	return dst
}
