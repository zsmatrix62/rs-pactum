package emtl

import (
	"fmt"
	"time"
)

// ErrorKind mirrors emtl-rs ErrorKind. Unsupported and CaptchaUnavailable are
// adapter-level additions required by pactum's error mapping.
type ErrorKind int

const (
	ErrorKindLogin ErrorKind = iota
	ErrorKindAPI
	ErrorKindSession
	ErrorKindTransport
	ErrorKindDecode
	ErrorKindCaptcha
	ErrorKindCaptchaUnavailable
	ErrorKindCrypto
	ErrorKindInvalidInput
	ErrorKindUnsupported
	ErrorKindOther
)

// Error is the EMTL low-level error. It carries the same semantic fields as
// emtl-rs Error plus RetryAfter/LoginAttempts needed by the broker adapter.
type Error struct {
	Kind          ErrorKind
	Message       string
	StatusCode    int
	Response      string
	RetryAfter    time.Duration
	LoginAttempts int
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("emtl error kind %d", e.Kind)
}

func newError(kind ErrorKind, message string) *Error {
	return &Error{Kind: kind, Message: message}
}

func loginError(message string) *Error {
	return newError(ErrorKindLogin, message)
}

func apiError(statusCode int, message, response string) *Error {
	return &Error{Kind: ErrorKindAPI, Message: message, StatusCode: statusCode, Response: response}
}

func sessionError(message string) *Error {
	return newError(ErrorKindSession, message)
}

func transportError(message string) *Error {
	return newError(ErrorKindTransport, message)
}

func decodeError(message string) *Error {
	return newError(ErrorKindDecode, message)
}

func cryptoError(message string) *Error {
	return newError(ErrorKindCrypto, message)
}

func invalidInputError(message string) *Error {
	return newError(ErrorKindInvalidInput, message)
}

func unsupportedError(message string) *Error {
	return newError(ErrorKindUnsupported, message)
}

func isKind(err error, kind ErrorKind) bool {
	e, ok := err.(*Error)
	return ok && e.Kind == kind
}

func asError(err error) *Error {
	if err == nil {
		return nil
	}
	if e, ok := err.(*Error); ok {
		return e
	}
	return &Error{Kind: ErrorKindOther, Message: err.Error()}
}
