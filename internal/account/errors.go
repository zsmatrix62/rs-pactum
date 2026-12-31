package account

import (
	"errors"
	"fmt"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
)

type LoginFailedError struct {
	Attempts int
	Locked   bool
	Cause    error
}

func (e *LoginFailedError) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("account login failed: %v", e.Cause)
	}
	return "account login failed"
}

func (e *LoginFailedError) Unwrap() error { return e.Cause }

type RateLimitError struct {
	RetryAfter time.Duration
}

func (e *RateLimitError) Error() string { return "rate limited" }

type BrokerUnavailableError struct {
	Reason string
	Err    error
}

func (e *BrokerUnavailableError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("broker unavailable: %v", e.Err)
	}
	return "broker unavailable"
}

func (e *BrokerUnavailableError) Unwrap() error { return e.Err }

type AccountOfflineError struct {
	Reason      broker.OfflineReason
	NextRetryAt *time.Time
}

func (e *AccountOfflineError) Error() string { return "account offline: " + string(e.Reason) }

var ErrAccountNotFound = errors.New("account not found")
