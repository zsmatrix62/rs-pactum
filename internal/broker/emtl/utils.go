package emtl

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
)

// RSAPublicKeyPEM is EMTL's production RSA public key (1024-bit, SPKI).
const RSAPublicKeyPEM = `-----BEGIN PUBLIC KEY-----
MIGfMA0GCSqGSIb3DQEBAQUAA4GNADCBiQKBgQDHdsyxT66pDG4p73yope7jxA92
c0AT4qIJ/xtbBcHkFPK77upnsfDTJiVEuQDH+MiMeb+XhCLNKZGp0yaUU6GlxZdp
+nLW8b7Kmijr3iepaDhcbVTsYBWchaWUXauj9Lrhz58/6AE/NF0aMolxIGpsi+ST
2hSHPu3GSXMdhPCkWQIDAQAB
-----END PUBLIC KEY-----
`

var (
	rsaKeyOnce sync.Once
	rsaKey     *rsa.PublicKey
	rsaKeyErr  error
)

func parseRSAPublicKey() (*rsa.PublicKey, error) {
	rsaKeyOnce.Do(func() {
		block, _ := pem.Decode([]byte(RSAPublicKeyPEM))
		if block == nil {
			rsaKeyErr = cryptoError("invalid RSA public key PEM")
			return
		}
		pub, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			rsaKeyErr = cryptoError(fmt.Sprintf("invalid RSA public key: %v", err))
			return
		}
		key, ok := pub.(*rsa.PublicKey)
		if !ok {
			rsaKeyErr = cryptoError("RSA public key has unexpected type")
			return
		}
		rsaKey = key
	})
	return rsaKey, rsaKeyErr
}

// EmtTradeEncrypt encrypts content with RSA PKCS#1 v1.5 and returns base64.
func EmtTradeEncrypt(content string) (string, error) {
	key, err := parseRSAPublicKey()
	if err != nil {
		return "", err
	}
	ct, err := rsa.EncryptPKCS1v15(rand.Reader, key, []byte(content))
	if err != nil {
		return "", cryptoError(fmt.Sprintf("failed to encrypt content: %v", err))
	}
	return base64.StdEncoding.EncodeToString(ct), nil
}

// RandomUnit returns a uniform float in [0, 1) with 53-bit precision.
func RandomUnit() float64 {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Match emtl-rs OsRng: entropy failure aborts rather than falling back to
		// predictable time-based randomness for login requests.
		panic("crypto/rand failed: " + err.Error())
	}
	var x uint64
	for i := 0; i < 8; i++ {
		x = (x << 8) | uint64(b[i])
	}
	return float64(x>>11) / float64(uint64(1)<<53)
}

// FormatFloat matches Rust's Debug formatting for floats: integral values keep
// a trailing ".0".
func FormatFloat(value float64) string {
	if math.IsNaN(value) {
		return "NaN"
	}
	if math.IsInf(value, 1) {
		return "inf"
	}
	if math.IsInf(value, -1) {
		return "-inf"
	}
	if value == 0 && math.Signbit(value) {
		return "-0.0"
	}
	s := strconv.FormatFloat(value, 'f', -1, 64)
	if !strings.ContainsAny(s, ".eE") {
		s += ".0"
	}
	return s
}

// PriceCentsToYuan converts integer cents to a Yuan decimal string without
// floating point, matching Rust Debug's shortest form for 2-decimal prices.
func PriceCentsToYuan(cents int64) string {
	if cents == 0 {
		return "0.0"
	}
	sign := ""
	var mag uint64
	if cents < 0 {
		sign = "-"
		if cents == math.MinInt64 {
			mag = 1 << 63
		} else {
			mag = uint64(-cents)
		}
	} else {
		mag = uint64(cents)
	}
	whole := mag / 100
	frac := mag % 100
	if frac == 0 {
		return sign + strconv.FormatUint(whole, 10) + ".0"
	}
	if frac%10 == 0 {
		return sign + strconv.FormatUint(whole, 10) + "." + strconv.FormatUint(frac/10, 10)
	}
	return sign + strconv.FormatUint(whole, 10) + "." + fmt.Sprintf("%02d", frac)
}

// ParseDecimalCents parses a decimal amount string into integer cents using
// exact decimal arithmetic (third decimal digit rounds half away from zero).
func ParseDecimalCents(raw string) (int64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	s = strings.ReplaceAll(s, ",", "")
	if s == "" {
		return 0, false
	}
	negative := false
	if s[0] == '+' || s[0] == '-' {
		negative = s[0] == '-'
		s = s[1:]
		if s == "" {
			return 0, false
		}
	}
	whole := s
	frac := ""
	if i := strings.IndexByte(s, '.'); i >= 0 {
		whole = s[:i]
		frac = s[i+1:]
		if strings.ContainsRune(frac, '.') {
			return 0, false
		}
	}
	if whole == "" && frac == "" {
		return 0, false
	}
	if whole != "" && !allDigits(whole) {
		return 0, false
	}
	if frac != "" && !allDigits(frac) {
		return 0, false
	}
	var wholeVal int64
	if whole != "" {
		v, err := strconv.ParseInt(whole, 10, 64)
		if err != nil || v < 0 {
			return 0, false
		}
		wholeVal = v
	}
	fracDigits := "00"
	if len(frac) >= 1 {
		fracDigits = string([]byte{frac[0], '0'})
	}
	if len(frac) >= 2 {
		fracDigits = frac[:2]
	}
	fracVal, err := strconv.ParseInt(fracDigits, 10, 64)
	if err != nil {
		return 0, false
	}
	const maxInt64 = int64(^uint64(0) >> 1)
	if wholeVal > maxInt64/100 {
		return 0, false
	}
	cents := wholeVal * 100
	if cents > maxInt64-fracVal {
		return 0, false
	}
	cents += fracVal
	if len(frac) >= 3 && frac[2] >= '5' {
		if cents == maxInt64 {
			return 0, false
		}
		cents++
	}
	if negative {
		return -cents, true
	}
	return cents, true
}

// ParseDecimalMicros parses a decimal yuan string into 1e-6 yuan units.
// Extra fractional digits beyond 6 are rounded half-up.
func ParseDecimalMicros(raw string) (int64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	s = strings.ReplaceAll(s, ",", "")
	if s == "" {
		return 0, false
	}
	negative := false
	if s[0] == '+' || s[0] == '-' {
		negative = s[0] == '-'
		s = s[1:]
		if s == "" {
			return 0, false
		}
	}
	whole := s
	frac := ""
	if i := strings.IndexByte(s, '.'); i >= 0 {
		whole = s[:i]
		frac = s[i+1:]
		if strings.ContainsRune(frac, '.') {
			return 0, false
		}
	}
	if whole == "" && frac == "" {
		return 0, false
	}
	if whole != "" && !allDigits(whole) {
		return 0, false
	}
	if frac != "" && !allDigits(frac) {
		return 0, false
	}
	var wholeVal int64
	if whole != "" {
		v, err := strconv.ParseInt(whole, 10, 64)
		if err != nil || v < 0 {
			return 0, false
		}
		wholeVal = v
	}
	fracDigits := "000000"
	if len(frac) >= 1 {
		fracDigits = frac[:min(len(frac), 6)] + fracDigits[min(len(frac), 6):]
	}
	fracVal, err := strconv.ParseInt(fracDigits, 10, 64)
	if err != nil {
		return 0, false
	}
	const maxInt64 = int64(^uint64(0) >> 1)
	if wholeVal > maxInt64/1_000_000 {
		return 0, false
	}
	micros := wholeVal * 1_000_000
	if micros > maxInt64-fracVal {
		return 0, false
	}
	micros += fracVal
	if len(frac) >= 7 && frac[6] >= '5' {
		if micros == maxInt64 {
			return 0, false
		}
		micros++
	}
	if negative {
		return -micros, true
	}
	return micros, true
}

// ParseIntString parses a decimal integer string (commas ignored).
func ParseIntString(raw string) (int64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	s = strings.ReplaceAll(s, ",", "")
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

var beijingZone = time.FixedZone("Asia/Shanghai", 8*3600)

func isLeapYear(year int) bool {
	return (year%4 == 0 && year%100 != 0) || year%400 == 0
}

func daysInMonth(year, month int) int {
	switch month {
	case 1, 3, 5, 7, 8, 10, 12:
		return 31
	case 4, 6, 9, 11:
		return 30
	case 2:
		if isLeapYear(year) {
			return 29
		}
		return 28
	default:
		return 0
	}
}

// NormalizeDate accepts YYYYMMDD or YYYY-MM-DD and returns YYYYMMDD.
func NormalizeDate(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	var ymd string
	if len(s) == 8 && allDigits(s) {
		ymd = s
	} else if len(s) == 10 && s[4] == '-' && s[7] == '-' &&
		allDigits(s[:4]) && allDigits(s[5:7]) && allDigits(s[8:]) {
		ymd = s[:4] + s[5:7] + s[8:]
	} else {
		return "", false
	}
	y, _ := strconv.Atoi(ymd[:4])
	m, _ := strconv.Atoi(ymd[4:6])
	d, _ := strconv.Atoi(ymd[6:8])
	if y <= 0 || m < 1 || m > 12 || d < 1 || d > daysInMonth(y, m) {
		return "", false
	}
	return ymd, true
}

func parseMarketDate(raw string) (int, int, int, bool) {
	ymd, ok := NormalizeDate(raw)
	if !ok {
		return 0, 0, 0, false
	}
	y, _ := strconv.Atoi(ymd[:4])
	m, _ := strconv.Atoi(ymd[4:6])
	d, _ := strconv.Atoi(ymd[6:8])
	return y, m, d, true
}

func parseClock(raw string) (int, int, int, bool) {
	s := strings.TrimSpace(raw)
	s = strings.ReplaceAll(s, ":", "")
	if len(s) < 6 || !allDigits(s) {
		return 0, 0, 0, false
	}
	h, err1 := strconv.Atoi(s[:2])
	m, err2 := strconv.Atoi(s[2:4])
	sec, err3 := strconv.Atoi(s[4:6])
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, 0, 0, false
	}
	if h < 0 || h > 23 || m < 0 || m > 59 || sec < 0 || sec > 59 {
		return 0, 0, 0, false
	}
	return h, m, sec, true
}

func parseMarketTime(dateRaw, clockRaw string) (time.Time, bool) {
	y, m, d, ok := parseMarketDate(dateRaw)
	if !ok {
		return time.Time{}, false
	}
	if strings.TrimSpace(clockRaw) == "" {
		return time.Date(y, time.Month(m), d, 0, 0, 0, 0, beijingZone), true
	}
	h, mm, s, ok := parseClock(clockRaw)
	if !ok {
		return time.Time{}, false
	}
	return time.Date(y, time.Month(m), d, h, mm, s, 0, beijingZone), true
}

// BeijingDate returns the Beijing calendar date of an instant.
func BeijingDate(t time.Time) time.Time {
	local := t.In(beijingZone)
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, beijingZone)
}

// StringLike accepts a JSON string or number, keeping numbers as their exact
// decimal text. Null becomes the empty string.
type StringLike string

func (s *StringLike) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*s = ""
		return nil
	}
	if trimmed[0] == '"' {
		var v string
		if err := jsonUnmarshalString([]byte(trimmed), &v); err != nil {
			return err
		}
		*s = StringLike(v)
		return nil
	}
	if trimmed[0] == '{' || trimmed[0] == '[' || trimmed[0] == 't' || trimmed[0] == 'f' {
		return invalidJSONTypeError("expected string or number")
	}
	*s = StringLike(trimmed)
	return nil
}

func (s StringLike) Trim() string {
	return strings.TrimSpace(string(s))
}

// IntLike accepts JSON numbers or numeric strings (as emtl-rs as_int_like).
type IntLike struct {
	Value int64
	Valid bool
}

// UnmarshalJSON mirrors emtl-rs as_int_like: JSON integers/floats (truncated
// toward zero and range-checked) and numeric strings are accepted; other
// JSON types simply yield Valid=false rather than failing the whole response.
func (v *IntLike) UnmarshalJSON(data []byte) error {
	v.Value, v.Valid = 0, false
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := jsonUnmarshalString([]byte(trimmed), &s); err != nil {
			return nil
		}
		s = strings.TrimSpace(s)
		if s == "" {
			return nil
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return nil
		}
		v.Value, v.Valid = n, true
		return nil
	}
	if trimmed[0] == '{' || trimmed[0] == '[' || trimmed[0] == 't' || trimmed[0] == 'f' || trimmed[0] == 'n' {
		return nil
	}
	if !strings.ContainsAny(trimmed, ".eE") {
		if n, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
			v.Value, v.Valid = n, true
			return nil
		}
	}
	f, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return nil
	}
	if !(f >= float64(math.MinInt64) && f < float64(math.MaxInt64)) {
		return nil
	}
	v.Value, v.Valid = int64(math.Trunc(f)), true
	return nil
}
