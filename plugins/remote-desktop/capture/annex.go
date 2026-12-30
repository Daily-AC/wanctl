package capture

import "bytes"

type parameterSets struct{ sps, pps []byte }
type accessUnit struct {
	data []byte
	idr  bool
}

// MFVideoFormat_H264 emits Annex B with either 3- or 4-byte start codes.
// The sequence header can arrive separately in the negotiated media type.
func (p *parameterSets) update(b []byte) accessUnit {
	var out accessUnit
	start := []byte{0, 0, 1}
	_, b, ok := bytes.Cut(b, start)
	for ok {
		var n []byte
		n, b, ok = bytes.Cut(b, start)
		if len(n) == 0 {
			continue
		}
		switch n[0] & 31 {
		case 7:
			p.sps = bytes.Clone(n)
			continue
		case 8:
			p.pps = bytes.Clone(n)
			continue
		case 5:
			if !out.idr {
				if len(p.sps) == 0 || len(p.pps) == 0 {
					return accessUnit{}
				}
				for _, set := range [][]byte{p.sps, p.pps} {
					out.data = append(append(out.data, start...), set...)
				}
				out.idr = true
			}
		}
		out.data = append(append(out.data, start...), n...)
	}
	return out
}
