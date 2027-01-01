package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/account"
	"github.com/zsmatrix62/rs-pactum/internal/broker"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/engine"
	"github.com/zsmatrix62/rs-pactum/internal/portfolio"
	"github.com/zsmatrix62/rs-pactum/internal/store"
)

type APIError struct {
	Status     int
	Code       string
	Message    string
	Details    json.RawMessage
	RetryAfter time.Duration
	Internal   error
}

func (e *APIError) Error() string { return e.Code + ": " + e.Message }

func fieldErrors(ve *contract.ValidationError) json.RawMessage {
	if ve == nil {
		return nil
	}
	b, _ := json.Marshal(struct {
		Fields []contract.FieldError `json:"fields"`
	}{Fields: ve.Fields})
	return b
}

func newAPIError(status int, code, message string) *APIError {
	return &APIError{Status: status, Code: code, Message: message}
}

func mapError(err error) *APIError {
	if err == nil {
		return nil
	}
	var direct *APIError
	if errors.As(err, &direct) {
		return direct
	}
	var ve *contract.ValidationError
	if errors.As(err, &ve) {
		return &APIError{Status: http.StatusBadRequest, Code: "VALIDATION_ERROR", Message: "contract validation failed", Details: fieldErrors(ve)}
	}
	if errors.Is(err, store.ErrInvalidCursor) {
		return newAPIError(http.StatusBadRequest, "INVALID_CURSOR", "invalid cursor")
	}
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, account.ErrAccountNotFound) {
		return newAPIError(http.StatusNotFound, "NOT_FOUND", "not found")
	}
	if errors.Is(err, store.ErrContractIDConflict) {
		return newAPIError(http.StatusConflict, "CONTRACT_ID_CONFLICT", "contract id conflict")
	}
	var dc *store.DirectionConflict
	if errors.As(err, &dc) {
		details, _ := json.Marshal(struct {
			Direction  contract.Direction  `json:"direction"`
			ContractID contract.ContractID `json:"contract_id"`
		}{Direction: dc.Direction, ContractID: dc.ContractID})
		return &APIError{Status: http.StatusConflict, Code: "DIRECTION_CONFLICT", Message: "direction conflict", Details: details}
	}
	if errors.Is(err, store.ErrAccountConflict) {
		return newAPIError(http.StatusConflict, "ACCOUNT_CONFLICT", "account conflict")
	}
	if errors.Is(err, store.ErrInvalidContractState) {
		return newAPIError(http.StatusConflict, "INVALID_CONTRACT_STATE", "invalid contract state")
	}
	if errors.Is(err, store.ErrResumeBlocked) {
		return newAPIError(http.StatusConflict, "RESUME_BLOCKED", "resume blocked")
	}
	var loginErr *account.LoginFailedError
	if errors.As(err, &loginErr) {
		return newAPIError(http.StatusUnprocessableEntity, "ACCOUNT_LOGIN_FAILED", "account login failed")
	}
	var rateErr *account.RateLimitError
	if errors.As(err, &rateErr) {
		ra := rateErr.RetryAfter
		if ra <= 0 {
			ra = time.Second
		}
		return &APIError{Status: http.StatusTooManyRequests, Code: "RATE_LIMITED", Message: "rate limited", RetryAfter: ra}
	}
	if errors.Is(err, engine.ErrCalendarUnavailable) || errors.Is(err, portfolio.ErrCalendarUnavailable) {
		return newAPIError(http.StatusServiceUnavailable, "CALENDAR_UNAVAILABLE", "calendar unavailable")
	}
	if errors.Is(err, portfolio.ErrUnsupported) {
		return newAPIError(http.StatusNotImplemented, "CAPABILITY_UNSUPPORTED", "broker capability unsupported")
	}
	if errors.Is(err, portfolio.ErrDataIncomplete) {
		return newAPIError(http.StatusServiceUnavailable, "BROKER_DATA_INCOMPLETE", "broker data incomplete")
	}
	var unavail *account.BrokerUnavailableError
	if errors.As(err, &unavail) {
		return newAPIError(http.StatusServiceUnavailable, "BROKER_UNAVAILABLE", "broker unavailable")
	}
	var offErr *account.AccountOfflineError
	if errors.As(err, &offErr) {
		return newAPIError(http.StatusServiceUnavailable, "BROKER_UNAVAILABLE", "broker unavailable")
	}
	var be *broker.BrokerError
	if errors.As(err, &be) {
		// Login-related errors already mapped above in account flows; generic broker failures are 503.
		return newAPIError(http.StatusServiceUnavailable, "BROKER_UNAVAILABLE", "broker unavailable")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return newAPIError(http.StatusGatewayTimeout, "REQUEST_TIMEOUT", "request timeout")
	}
	return &APIError{Status: http.StatusInternalServerError, Code: "INTERNAL_ERROR", Message: "internal error", Internal: err}
}

func writeError(w http.ResponseWriter, r *http.Request, logger *slog.Logger, err error) {
	ae := mapError(err)
	if ae == nil {
		ae = newAPIError(http.StatusInternalServerError, "INTERNAL_ERROR", "internal error")
	}
	if ae.Status >= 500 {
		logger.Error("request failed", "request_id", requestIDFrom(r.Context()), "status", ae.Status, "code", ae.Code, "error", ae.Internal, "err", err)
	}
	if ae.RetryAfter > 0 {
		secs := int64(math.Ceil(ae.RetryAfter.Seconds()))
		if secs < 1 {
			secs = 1
		}
		w.Header().Set("Retry-After", strconv.FormatInt(secs, 10))
	}
	type payload struct {
		Code    string          `json:"code"`
		Message string          `json:"message"`
		Details json.RawMessage `json:"details,omitempty"`
	}
	body := struct {
		Error payload `json:"error"`
	}{Error: payload{Code: ae.Code, Message: ae.Message, Details: ae.Details}}
	writeJSON(w, ae.Status, body)
}
