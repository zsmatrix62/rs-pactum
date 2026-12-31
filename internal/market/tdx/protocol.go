package tdx

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"fmt"
	"io"
	"math"
)

const (
	protocolMagic      = 0x010C
	responseHeaderSize = 16
	maxFrameBytes      = 16 << 20
	maxDecompressed    = 64 << 20

	cmdQuotes       = 0x05053E
	cmdSecurityList = 0x0450

	marketSZ uint8 = 0
	marketSH uint8 = 1
	marketBJ uint8 = 2
)

// Handshake packets copied from tdxfeed (command 1/2/3).
var (
	setupCmd1 = []byte{0x0c, 0x02, 0x18, 0x93, 0x00, 0x01, 0x03, 0x00, 0x03, 0x00, 0x0d, 0x00, 0x01}
	setupCmd2 = []byte{0x0c, 0x02, 0x18, 0x94, 0x00, 0x01, 0x03, 0x00, 0x03, 0x00, 0x0d, 0x00, 0x02}
	setupCmd3 = []byte{
		0x0c, 0x03, 0x18, 0x99, 0x00, 0x01, 0x20, 0x00, 0x20, 0x00, 0xdb, 0x0f, 0xd5, 0xd0, 0xc9, 0xcc,
		0xd6, 0xa4, 0xa8, 0xaf, 0x00, 0x00, 0x00, 0x8f, 0xc2, 0x25, 0x40, 0x13, 0x00, 0x00, 0xd5, 0x00,
		0xc9, 0xcc, 0xbd, 0xf0, 0xd7, 0xea, 0x00, 0x00, 0x00, 0x02,
	}
)

func codeBytes(code string) [6]byte {
	var out [6]byte
	copy(out[:], code)
	return out
}

func buildSecurityQuotesPacket(market uint8, code string) []byte {
	const count = 1
	pkgLen := uint16(count*7 + 12)
	out := make([]byte, 0, 22+7)
	out = binary.LittleEndian.AppendUint16(out, protocolMagic)
	out = binary.LittleEndian.AppendUint32(out, 0x02006320)
	out = binary.LittleEndian.AppendUint16(out, pkgLen)
	out = binary.LittleEndian.AppendUint16(out, pkgLen)
	out = binary.LittleEndian.AppendUint32(out, cmdQuotes)
	out = binary.LittleEndian.AppendUint32(out, 0)
	out = binary.LittleEndian.AppendUint16(out, 0)
	out = binary.LittleEndian.AppendUint16(out, count)
	out = append(out, market)
	cb := codeBytes(code)
	out = append(out, cb[:]...)
	return out
}

func buildSecurityListPacket(market uint8, start uint16) []byte {
	out := []byte{0x0c, 0x01, 0x18, 0x64, 0x01, 0x01, 0x06, 0x00, 0x06, 0x00, 0x50, 0x04}
	out = binary.LittleEndian.AppendUint16(out, uint16(market))
	out = binary.LittleEndian.AppendUint16(out, start)
	return out
}

type cursor struct {
	b   []byte
	pos int
}

func (r *cursor) u8() (uint8, error) {
	if r.pos+1 > len(r.b) {
		return 0, fmt.Errorf("%w: truncated u8", ErrDecode)
	}
	v := r.b[r.pos]
	r.pos++
	return v, nil
}

func (r *cursor) bytes(n int) ([]byte, error) {
	if n < 0 || r.pos+n > len(r.b) {
		return nil, fmt.Errorf("%w: truncated %d bytes", ErrDecode, n)
	}
	v := r.b[r.pos : r.pos+n]
	r.pos += n
	return v, nil
}

func (r *cursor) u16() (uint16, error) {
	b, err := r.bytes(2)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint16(b), nil
}

func (r *cursor) u32() (uint32, error) {
	b, err := r.bytes(4)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(b), nil
}

// price decodes TDX's signed variable-length integer.
func (r *cursor) price() (int64, error) {
	first, err := r.u8()
	if err != nil {
		return 0, err
	}
	sign := first&0x40 != 0
	magnitude := uint64(first & 0x3F)
	shift := uint(6)
	if first&0x80 != 0 {
		for {
			b, err := r.u8()
			if err != nil {
				return 0, err
			}
			if shift >= 63 {
				return 0, fmt.Errorf("%w: price varint too long", ErrDecode)
			}
			chunk := uint64(b & 0x7F)
			if chunk > math.MaxInt64>>shift {
				return 0, fmt.Errorf("%w: price varint overflow", ErrDecode)
			}
			magnitude |= chunk << shift
			shift += 7
			if b&0x80 == 0 {
				break
			}
		}
	}
	if magnitude > math.MaxInt64 {
		return 0, fmt.Errorf("%w: price varint overflow", ErrDecode)
	}
	result := int64(magnitude)
	if sign {
		return -result, nil
	}
	return result, nil
}

// decodeVolume decodes TDX's variable-length float encoding (used for pre_close).
func decodeVolume(vol int64) float64 {
	if vol == 0 {
		return 0
	}
	logpoint := vol >> 24
	hleax := (vol >> 16) & 0xFF
	lheax := (vol >> 8) & 0xFF
	lleax := vol & 0xFF
	dwEcx := logpoint*2 - 0x7F
	dwEdx := logpoint*2 - 0x86
	dwEsi := logpoint*2 - 0x8E
	dwEax := logpoint*2 - 0x96

	tmp := dwEcx
	if tmp < 0 {
		tmp = -tmp
	}
	part6 := math.Pow(2, float64(tmp))
	if dwEcx < 0 {
		part6 = 1 / part6
	}
	var part4 float64
	if hleax > 0x80 {
		part4 = math.Pow(2, float64(dwEdx))*128 + float64(hleax&0x7F)*math.Pow(2, float64(dwEdx+1))
	} else if dwEdx >= 0 {
		part4 = math.Pow(2, float64(dwEdx)) * float64(hleax)
	} else {
		part4 = (1 / math.Pow(2, float64(-dwEdx))) * float64(hleax)
	}
	part3 := math.Pow(2, float64(dwEsi)) * float64(lheax)
	part1 := math.Pow(2, float64(dwEax)) * float64(lleax)
	if hleax&0x80 != 0 {
		part3 *= 2
		part1 *= 2
	}
	return part6 + part4 + part3 + part1
}

func securityType(market uint8, code string) uint8 {
	switch market {
	case marketSH:
		switch {
		case hasPrefix(code, "60") || hasPrefix(code, "68"):
			return 1
		case hasPrefix(code, "90"):
			return 2
		case hasPrefix(code, "519"):
			return 5
		case hasPrefix(code, "50") || hasPrefix(code, "51") || hasPrefix(code, "58"):
			return 3
		case hasPrefix(code, "11") || hasPrefix(code, "13"):
			return 4
		case hasPrefix(code, "000"):
			return 0
		}
	case marketSZ:
		switch {
		case hasPrefix(code, "39"):
			return 0
		case hasPrefix(code, "00") || hasPrefix(code, "30"):
			return 1
		case hasPrefix(code, "20"):
			return 2
		case hasPrefix(code, "15") || hasPrefix(code, "16"):
			return 3
		case hasPrefix(code, "10") || hasPrefix(code, "12") || hasPrefix(code, "13"):
			return 4
		}
	}
	return 1
}

func hasPrefix(s, prefix string) bool { return len(s) >= len(prefix) && s[:len(prefix)] == prefix }

func securityScale(market uint8, code string) int64 {
	switch securityType(market, code) {
	case 0, 1:
		return 100
	case 2, 3:
		return 1000
	case 4:
		return 10000
	default:
		return 100000
	}
}

type rawQuote struct {
	market       uint8
	code         string
	priceRaw     int64
	lastCloseRaw int64
	bid1Raw      int64
	ask1Raw      int64
}

func parseQuote(r *cursor) (rawQuote, error) {
	var q rawQuote
	market, err := r.u8()
	if err != nil {
		return q, err
	}
	cb, err := r.bytes(6)
	if err != nil {
		return q, err
	}
	q.market = market
	q.code = trimCode(cb)
	if _, err = r.u16(); err != nil { // active1
		return q, err
	}
	priceRaw, err := r.price()
	if err != nil {
		return q, err
	}
	lastCloseDiff, err := r.price()
	if err != nil {
		return q, err
	}
	for i := 0; i < 3; i++ { // open, high, low diffs
		if _, err = r.price(); err != nil {
			return q, err
		}
	}
	for i := 0; i < 4; i++ { // reversed0, reversed1, vol, cur_vol
		if _, err = r.price(); err != nil {
			return q, err
		}
	}
	if _, err = r.u32(); err != nil { // amount
		return q, err
	}
	for i := 0; i < 4; i++ { // s_vol, b_vol, reversed2, reversed3
		if _, err = r.price(); err != nil {
			return q, err
		}
	}
	var bid1Diff, ask1Diff int64
	for i := 0; i < 5; i++ {
		bd, err := r.price()
		if err != nil {
			return q, err
		}
		ad, err := r.price()
		if err != nil {
			return q, err
		}
		if _, err = r.price(); err != nil { // bid vol
			return q, err
		}
		if _, err = r.price(); err != nil { // ask vol
			return q, err
		}
		if i == 0 {
			bid1Diff, ask1Diff = bd, ad
		}
	}
	if _, err = r.u16(); err != nil { // reversed4
		return q, err
	}
	for i := 0; i < 4; i++ { // reversed5..8
		if _, err = r.price(); err != nil {
			return q, err
		}
	}
	if _, err = r.u16(); err != nil { // reversed9
		return q, err
	}
	if _, err = r.u16(); err != nil { // active2
		return q, err
	}
	q.priceRaw = priceRaw
	if q.lastCloseRaw, err = safeAdd(priceRaw, lastCloseDiff); err != nil {
		return q, err
	}
	if q.bid1Raw, err = safeAdd(priceRaw, bid1Diff); err != nil {
		return q, err
	}
	if q.ask1Raw, err = safeAdd(priceRaw, ask1Diff); err != nil {
		return q, err
	}
	return q, nil
}

func safeAdd(a, b int64) (int64, error) {
	if (b > 0 && a > math.MaxInt64-b) || (b < 0 && a < math.MinInt64-b) {
		return 0, fmt.Errorf("%w: price addition overflow", ErrDecode)
	}
	return a + b, nil
}

func parseSecurityQuotes(body []byte) ([]rawQuote, error) {
	if len(body) < 4 {
		return nil, fmt.Errorf("%w: quote response too short (%d)", ErrDecode, len(body))
	}
	count := int(binary.LittleEndian.Uint16(body[2:4]))
	r := &cursor{b: body, pos: 4}
	out := make([]rawQuote, 0, minInt(count, 64))
	for i := 0; i < count; i++ {
		q, err := parseQuote(r)
		if err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, nil
}

type rawSecurity struct {
	code         string
	volunit      uint16
	name         string
	decimalPoint uint8
	preClose     float64
}

const securityRecordSize = 29

func parseSecurityList(body []byte) ([]rawSecurity, error) {
	if len(body) < 2 {
		return nil, fmt.Errorf("%w: security list response too short", ErrDecode)
	}
	count := int(binary.LittleEndian.Uint16(body[0:2]))
	if len(body) < 2+count*securityRecordSize {
		return nil, fmt.Errorf("%w: security list truncated: need %d, got %d", ErrDecode, 2+count*securityRecordSize, len(body))
	}
	out := make([]rawSecurity, 0, minInt(count, 256))
	for i := 0; i < count; i++ {
		off := 2 + i*securityRecordSize
		rec := body[off : off+securityRecordSize]
		preRaw := binary.LittleEndian.Uint32(rec[21:25])
		out = append(out, rawSecurity{
			code:         trimCode(rec[0:6]),
			volunit:      binary.LittleEndian.Uint16(rec[6:8]),
			name:         decodeGBK(trimNameBytes(rec[8:16])),
			decimalPoint: rec[20],
			preClose:     decodeVolume(int64(preRaw)),
		})
	}
	return out, nil
}

func trimCode(b []byte) string {
	end := len(b)
	for end > 0 && (b[end-1] == 0 || b[end-1] == ' ') {
		end--
	}
	return string(b[:end])
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func decompress(data []byte) ([]byte, error) {
	zr, err := zlib.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDecompress, err)
	}
	defer zr.Close()
	out, err := io.ReadAll(io.LimitReader(zr, maxDecompressed+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDecompress, err)
	}
	if len(out) > maxDecompressed {
		return nil, fmt.Errorf("%w: decompressed payload too large", ErrDecompress)
	}
	return out, nil
}
