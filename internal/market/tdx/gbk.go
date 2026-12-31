package tdx

import (
	"strings"
	"unicode"
)

// decodeGBK decodes GBK bytes used for TDX security names.
func decodeGBK(b []byte) string {
	var sb strings.Builder
	for i := 0; i < len(b); {
		c := b[i]
		if c < 0x80 {
			sb.WriteByte(c)
			i++
			continue
		}
		if c >= 0x81 && c <= 0xFE && i+1 < len(b) {
			t := b[i+1]
			if (t >= 0x40 && t <= 0x7E) || (t >= 0x80 && t <= 0xFE) {
				ti := int(t - 0x40)
				if t > 0x7F {
					ti--
				}
				idx := int(c-0x81)*190 + ti
				if idx >= 0 && idx < len(gbkTable) {
					if r := rune(gbkTable[idx]); r != 0 {
						sb.WriteRune(r)
						i += 2
						continue
					}
				}
			}
		}
		sb.WriteRune(unicode.ReplacementChar)
		i++
	}
	return sb.String()
}

// trimNameBytes removes the NUL/space padding TDX uses in fixed-width name fields.
func trimNameBytes(b []byte) []byte {
	end := len(b)
	for end > 0 && (b[end-1] == 0 || b[end-1] == ' ') {
		end--
	}
	start := 0
	for start < end && (b[start] == 0 || b[start] == ' ') {
		start++
	}
	return b[start:end]
}
