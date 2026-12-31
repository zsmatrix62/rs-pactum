package tdx

import "errors"

// Typed sentinel errors; callers can use errors.Is to classify failures.
var (
	ErrConfig        = errors.New("tdx: invalid config")
	ErrInvalidSymbol = errors.New("tdx: invalid symbol")
	ErrDial          = errors.New("tdx: dial failed")
	ErrTimeout       = errors.New("tdx: timeout")
	ErrDisconnected  = errors.New("tdx: disconnected")
	ErrDecode        = errors.New("tdx: decode failed")
	ErrDecompress    = errors.New("tdx: decompress failed")
	ErrEmptyResponse = errors.New("tdx: empty response")
	ErrNotFound      = errors.New("tdx: not found")
	ErrMissingField  = errors.New("tdx: missing required field")
)
