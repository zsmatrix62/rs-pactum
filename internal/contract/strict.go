package contract

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	maxStrictDepth  = 32
	maxStrictTokens = 20000
)

// StrictDecoder is a schema-driven JSON decoder: it rejects unknown/duplicate
// fields, request nulls, wrong types, trailing data, and enforces depth/token limits.
type StrictDecoder struct {
	dec    *json.Decoder
	tokens int
	depth  int
}

func NewStrictDecoder(data []byte) *StrictDecoder {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	return &StrictDecoder{dec: d}
}

func (d *StrictDecoder) raw() (json.Token, error) {
	tok, err := d.dec.Token()
	if err != nil {
		if err == io.EOF {
			return nil, FieldErrorf("$", "unexpected end of JSON")
		}
		return nil, FieldErrorf("$", "invalid JSON")
	}
	d.tokens++
	if d.tokens > maxStrictTokens {
		return nil, FieldErrorf("$", "too many JSON tokens")
	}
	return tok, nil
}

func (d *StrictDecoder) value(path string) (json.Token, error) {
	tok, err := d.raw()
	if err != nil {
		return nil, err
	}
	if tok == nil {
		return nil, FieldErrorf(path, "null is not allowed")
	}
	return tok, nil
}

// End ensures only whitespace remains after the top-level JSON value.
func (d *StrictDecoder) End() error {
	if _, err := d.raw(); err == nil {
		return FieldErrorf("$", "trailing data")
	} else if ve, ok := err.(*ValidationError); ok {
		if len(ve.Fields) > 0 && ve.Fields[0].Reason == "unexpected end of JSON" {
			return nil
		}
		return ve
	}
	return nil
}

// Object decodes a JSON object with exact case-sensitive field names and required fields.
func (d *StrictDecoder) Object(path string, required []string, handlers map[string]func(*StrictDecoder, string) error) error {
	if d.depth >= maxStrictDepth {
		return FieldErrorf(path, "JSON nesting too deep")
	}
	start, err := d.value(path)
	if err != nil {
		return err
	}
	delim, ok := start.(json.Delim)
	if !ok || delim != '{' {
		return FieldErrorf(path, "must be a JSON object")
	}
	d.depth++
	defer func() { d.depth-- }()
	seen := make(map[string]bool, len(handlers))
	for {
		tok, err := d.raw()
		if err != nil {
			return err
		}
		if delim, ok := tok.(json.Delim); ok && delim == '}' {
			break
		}
		key, ok := tok.(string)
		if !ok {
			return FieldErrorf(path, "object key must be a string")
		}
		if seen[key] {
			return FieldErrorf(joinField(path, key), "duplicate field")
		}
		seen[key] = true
		h, ok := handlers[key]
		if !ok {
			return FieldErrorf(joinField(path, key), "unknown field")
		}
		fieldPath := joinField(path, key)
		if err := h(d, fieldPath); err != nil {
			return err
		}
	}
	for _, name := range required {
		if !seen[name] {
			return FieldErrorf(joinField(path, name), "is required")
		}
	}
	return nil
}

func joinField(base, key string) string {
	if base == "" {
		return key
	}
	return base + "." + key
}

func (d *StrictDecoder) String(path string) (string, error) {
	tok, err := d.value(path)
	if err != nil {
		return "", err
	}
	s, ok := tok.(string)
	if !ok {
		return "", FieldErrorf(path, "must be a string")
	}
	return s, nil
}

func (d *StrictDecoder) Bool(path string) (bool, error) {
	tok, err := d.value(path)
	if err != nil {
		return false, err
	}
	b, ok := tok.(bool)
	if !ok {
		return false, FieldErrorf(path, "must be a boolean")
	}
	return b, nil
}

func (d *StrictDecoder) Int64(path string, min, max int64) (int64, error) {
	tok, err := d.value(path)
	if err != nil {
		return 0, err
	}
	num, ok := tok.(json.Number)
	if !ok {
		return 0, FieldErrorf(path, "must be an integer")
	}
	s := num.String()
	if strings.ContainsAny(s, ".eE") {
		return 0, FieldErrorf(path, "must be an integer")
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, FieldErrorf(path, "must be an integer in range")
	}
	if v < min {
		return 0, FieldErrorf(path, "must be >= "+strconv.FormatInt(min, 10))
	}
	if v > max {
		return 0, FieldErrorf(path, "must be <= "+strconv.FormatInt(max, 10))
	}
	return v, nil
}

func (d *StrictDecoder) PriceCents(path string) (PriceCents, error) {
	tok, err := d.value(path)
	if err != nil {
		return 0, err
	}
	num, ok := tok.(json.Number)
	if !ok {
		return 0, FieldErrorf(path, "must be a number")
	}
	s := num.String()
	if s == "" || strings.ContainsAny(s, "eE+") {
		return 0, FieldErrorf(path, "must be a positive number with at most 2 decimal places")
	}
	parts := strings.Split(s, ".")
	if len(parts) > 2 || parts[0] == "" {
		return 0, FieldErrorf(path, "must be a positive number with at most 2 decimal places")
	}
	if len(parts) == 2 && (len(parts[1]) == 0 || len(parts[1]) > 2) {
		return 0, FieldErrorf(path, "must have at most 2 decimal places")
	}
	if strings.HasPrefix(parts[0], "-") {
		return 0, FieldErrorf(path, "must be > 0")
	}
	whole, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || whole < 0 || whole > math.MaxInt64/100 {
		return 0, FieldErrorf(path, "number out of range")
	}
	var frac int64
	if len(parts) == 2 {
		f := parts[1]
		if len(f) == 1 {
			f += "0"
		}
		frac, err = strconv.ParseInt(f, 10, 64)
		if err != nil {
			return 0, FieldErrorf(path, "invalid decimal")
		}
	}
	cents := whole*100 + frac
	if cents <= 0 {
		return 0, FieldErrorf(path, "must be > 0")
	}
	return PriceCents(cents), nil
}

func (d *StrictDecoder) Timestamp(path string) (time.Time, error) {
	s, err := d.String(path)
	if err != nil {
		return time.Time{}, err
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, FieldErrorf(path, "must be RFC3339 with timezone")
	}
	return t, nil
}
