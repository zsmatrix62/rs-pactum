package account

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
	"github.com/zsmatrix62/rs-pactum/internal/clock"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/store"
)

type Factory func(kind contract.BrokerType) (broker.Broker, error)

type Limits struct {
	LoginFailThreshold int
	LoginHardLimit     int
	CooldownBase       time.Duration
	CooldownMax        time.Duration
}

type entry struct {
	mu     sync.Mutex
	row    store.AccountRow
	broker broker.Broker
	state  broker.SessionState
}

type coolingState struct {
	until time.Time
}

type identFailState struct {
	count   int
	updated time.Time
}

type solverFailState struct {
	count int
	next  time.Time
}

type lockEntry struct {
	ch   chan struct{}
	refs int
}

const (
	accountMapCapacity = 10000
	identFailTTL       = 24 * time.Hour
)

type Service struct {
	st         *store.Store
	encKeys    *Keyring
	fpKeys     *Keyring
	clk        clock.Clock
	factory    Factory
	limits     Limits
	mu         sync.Mutex
	entries    map[contract.AccountKey]*entry
	locks      map[string]*lockEntry
	cooling    map[string]coolingState
	identFail  map[string]identFailState
	solverFail map[string]solverFailState
}

func NewService(st *store.Store, enc, fp *Keyring, clk clock.Clock, factory Factory, limits Limits) *Service {
	if clk == nil {
		clk = clock.System()
	}
	if limits.LoginFailThreshold <= 0 {
		limits.LoginFailThreshold = 5
	}
	if limits.LoginHardLimit <= 0 {
		limits.LoginHardLimit = 20
	}
	if limits.CooldownBase <= 0 {
		limits.CooldownBase = time.Minute
	}
	if limits.CooldownMax <= 0 {
		limits.CooldownMax = 15 * time.Minute
	}
	return &Service{st: st, encKeys: enc, fpKeys: fp, clk: clk, factory: factory, limits: limits,
		entries: map[contract.AccountKey]*entry{}, locks: map[string]*lockEntry{}, cooling: map[string]coolingState{},
		identFail: map[string]identFailState{}, solverFail: map[string]solverFailState{}}
}

func (s *Service) lockFor(ctx context.Context, key string) (func(), error) {
	s.mu.Lock()
	le, ok := s.locks[key]
	if !ok {
		le = &lockEntry{ch: make(chan struct{}, 1)}
		le.ch <- struct{}{}
		s.locks[key] = le
	}
	le.refs++
	s.mu.Unlock()
	release := func() {
		s.mu.Lock()
		le.refs--
		if le.refs == 0 && s.locks[key] == le {
			delete(s.locks, key)
		}
		s.mu.Unlock()
	}
	select {
	case <-ctx.Done():
		release()
		return nil, ctx.Err()
	default:
	}
	select {
	case <-ctx.Done():
		release()
		return nil, ctx.Err()
	case <-le.ch:
		if err := ctx.Err(); err != nil {
			le.ch <- struct{}{}
			release()
			return nil, err
		}
	}
	return func() {
		le.ch <- struct{}{}
		release()
	}, nil
}

func (s *Service) entryFor(key contract.AccountKey) *entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.entries[key]
}

func (s *Service) putEntry(e *entry) {
	s.mu.Lock()
	s.entries[e.row.AccountKey] = e
	s.mu.Unlock()
}

func (s *Service) LoadAccounts(ctx context.Context) ([]store.AccountRow, error) {
	rows, err := s.st.ListStartupAccounts(ctx)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if !s.fpKeys.Has(row.IdentityFingerprintKeyID) {
			return nil, fmt.Errorf("account %s references missing fingerprint key %q", row.AccountKey, row.IdentityFingerprintKeyID)
		}
		e := &entry{row: row, state: broker.SessionState{Status: broker.SessionOffline}}
		if row.LoginLockedAt != nil {
			e.state.OfflineReason = broker.OfflineAuthFailed
		}
		s.putEntry(e)
	}
	return rows, nil
}

func (s *Service) GetAccountRow(ctx context.Context, callerID contract.CallerID, key contract.AccountKey) (store.AccountRow, error) {
	if e := s.entryFor(key); e != nil {
		e.mu.Lock()
		row := e.row
		e.mu.Unlock()
		if row.CallerID == callerID {
			return row, nil
		}
	}
	return s.st.GetAccount(ctx, callerID, key)
}

func (s *Service) State(key contract.AccountKey) broker.SessionState {
	if e := s.entryFor(key); e != nil {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.state
	}
	return broker.SessionState{Status: broker.SessionOffline}
}

func (s *Service) lookupByIdentity(ctx context.Context, brokerType contract.BrokerType, identity string) (store.AccountRow, bool, error) {
	for _, cand := range FingerprintCandidates(s.fpKeys, brokerType, identity) {
		row, err := s.st.GetAccountByFingerprint(ctx, brokerType, cand.Value)
		if err == nil {
			return row, true, nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return store.AccountRow{}, false, err
		}
	}
	return store.AccountRow{}, false, nil
}

func validateCredential(brokerType contract.BrokerType, cred broker.Credential) error {
	switch brokerType {
	case contract.BrokerEMTL:
		if cred.Username == "" || cred.Password == "" {
			return contract.FieldErrorf("credentials", "username and password are required")
		}
	case contract.BrokerMiaoxiang:
		if cred.APIKey == "" {
			return contract.FieldErrorf("credentials.api_key", "is required")
		}
	default:
		return contract.FieldErrorf("broker_type", "must be emtl or miaoxiang")
	}
	return nil
}

// CreateOrReopen logs in and atomically creates/reopens an account.
func (s *Service) CreateOrReopen(ctx context.Context, callerID contract.CallerID, brokerType contract.BrokerType, clientAccountID string, cred broker.Credential, now time.Time) (store.AccountRow, bool, error) {
	cred.Username = strings.TrimSpace(cred.Username)
	cred.APIKey = strings.TrimSpace(cred.APIKey)
	if err := validateCredential(brokerType, cred); err != nil {
		return store.AccountRow{}, false, err
	}
	identity := IdentityValue(brokerType, cred)
	existing, found, err := s.lookupByIdentity(ctx, brokerType, identity)
	if err != nil {
		return store.AccountRow{}, false, err
	}
	if found && existing.CallerID != callerID {
		return store.AccountRow{}, false, store.ErrAccountConflict
	}
	// Pre-check alias conflict before any broker call.
	if existingAlias, aerr := s.st.GetAccountByAlias(ctx, callerID, clientAccountID); aerr == nil {
		if !found || existingAlias.AccountKey != existing.AccountKey {
			return store.AccountRow{}, false, store.ErrAccountConflict
		}
	} else if !errors.Is(aerr, store.ErrNotFound) {
		return store.AccountRow{}, false, aerr
	}
	newLockKey := "new:" + string(brokerType) + ":" + fpHex(s.fpKeys, brokerType, identity)
	lockKey := newLockKey
	if found {
		lockKey = "acct:" + string(existing.AccountKey)
	}
	unlock, err := s.lockFor(ctx, lockKey)
	if err != nil {
		return store.AccountRow{}, false, err
	}
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	// Re-check after acquiring identity/account lock; switch to the account lock if
	// another request created the row while we waited on the identity lock.
	existing2, found2, err := s.lookupByIdentity(ctx, brokerType, identity)
	if err != nil {
		return store.AccountRow{}, false, err
	}
	if found2 {
		if existing2.CallerID != callerID {
			return store.AccountRow{}, false, store.ErrAccountConflict
		}
		if lockKey != "acct:"+string(existing2.AccountKey) {
			unlock()
			unlock = nil
			lockKey = "acct:" + string(existing2.AccountKey)
			unlock, err = s.lockFor(ctx, lockKey)
			if err != nil {
				return store.AccountRow{}, false, err
			}
			existing2, found2, err = s.lookupByIdentity(ctx, brokerType, identity)
			if err != nil {
				return store.AccountRow{}, false, err
			}
			if !found2 || existing2.CallerID != callerID {
				return store.AccountRow{}, false, store.ErrAccountConflict
			}
		}
		existing, found = existing2, true
	} else {
		found = false
	}
	budgetKey := "new:" + string(brokerType) + ":" + fpHex(s.fpKeys, brokerType, identity)
	if found {
		budgetKey = "acct:" + string(existing.AccountKey)
		if until, ok := s.coolingUntil(budgetKey, now); ok {
			return store.AccountRow{}, false, &RateLimitError{RetryAfter: until.Sub(now)}
		}
	} else {
		if until, ok := s.coolingUntil(budgetKey, now); ok {
			return store.AccountRow{}, false, &RateLimitError{RetryAfter: until.Sub(now)}
		}
	}
	if _, ok := s.solverBackoffUntil(budgetKey, now); ok {
		return store.AccountRow{}, false, &RateLimitError{RetryAfter: s.limits.CooldownBase}
	}
	maxAttempts := s.limits.LoginFailThreshold
	if maxAttempts > 8 {
		maxAttempts = 8
	}
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	candidate, err := s.factory(brokerType)
	if err != nil {
		return store.AccountRow{}, false, &BrokerUnavailableError{Reason: "broker_config", Err: err}
	}
	_, loginErr := candidate.Login(ctx, broker.LoginRequest{Credential: cred, MaxAttempts: maxAttempts})
	if loginErr != nil {
		return store.AccountRow{}, false, s.handleLoginError(ctx, budgetKey, existing, found, loginErr, now, false, nil)
	}
	accountKey := existing.AccountKey
	if !found {
		id, err := NewID("acc")
		if err != nil {
			return store.AccountRow{}, false, err
		}
		accountKey = contract.AccountKey(id)
	}
	fpKeyID := s.fpKeys.DefaultID()
	var fp [32]byte
	if found {
		fpKeyID = existing.IdentityFingerprintKeyID
		fp = existing.IdentityFingerprint
	} else {
		k, _ := s.fpKeys.Key(fpKeyID)
		fp = Fingerprint(k, brokerType, identity)
	}
	cipherText, encKeyID, err := EncryptSecret(s.encKeys, brokerType, accountKey, cred)
	if err != nil {
		return store.AccountRow{}, false, err
	}
	payload, _ := json.Marshal(struct {
		BrokerType      contract.BrokerType `json:"broker_type"`
		ClientAccountID string              `json:"client_account_id"`
	}{brokerType, clientAccountID})
	row, created, err := s.st.UpsertAccountSecret(ctx, store.AccountUpsert{
		AccountKey: accountKey, CallerID: callerID, BrokerType: brokerType, IdentityFingerprint: fp,
		IdentityFingerprintKeyID: fpKeyID, ClientAccountID: clientAccountID, Ciphertext: cipherText, KeyID: encKeyID,
		AuditPayload: payload, Now: now,
	})
	if err != nil {
		return store.AccountRow{}, false, err
	}
	e := &entry{row: row, broker: candidate, state: broker.SessionState{Status: broker.SessionOnline}, mu: sync.Mutex{}}
	// Preserve existing lock while swapping entry.
	if old := s.entryFor(accountKey); old != nil {
		old.mu.Lock()
		old.row = row
		old.broker = candidate
		old.state = broker.SessionState{Status: broker.SessionOnline}
		old.mu.Unlock()
	} else {
		s.putEntry(e)
	}
	s.clearCooling(budgetKey)
	s.clearIdentityFail(budgetKey)
	return row, created, nil
}

func fpHex(kr *Keyring, brokerType contract.BrokerType, identity string) string {
	fp := defaultFingerprint(kr, brokerType, identity)
	return hex.EncodeToString(fp[:])
}

func defaultFingerprint(kr *Keyring, brokerType contract.BrokerType, identity string) [32]byte {
	k, _ := kr.Key(kr.DefaultID())
	return Fingerprint(k, brokerType, identity)
}

func (s *Service) coolingUntil(key string, now time.Time) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.cooling[key]
	if !ok {
		return time.Time{}, false
	}
	if !now.Before(c.until) {
		delete(s.cooling, key)
		return time.Time{}, false
	}
	return c.until, true
}

func (s *Service) setCooling(key string, until time.Time) {
	s.mu.Lock()
	if len(s.cooling) >= accountMapCapacity {
		s.pruneCoolingLocked(time.Time{})
	}
	if len(s.cooling) >= accountMapCapacity {
		var oldestKey string
		var oldest time.Time
		for k, v := range s.cooling {
			if oldestKey == "" || v.until.Before(oldest) {
				oldestKey, oldest = k, v.until
			}
		}
		delete(s.cooling, oldestKey)
	}
	s.cooling[key] = coolingState{until: until}
	s.mu.Unlock()
}

func (s *Service) pruneCoolingLocked(now time.Time) {
	if now.IsZero() {
		now = s.clk.Now().UTC()
	}
	for k, v := range s.cooling {
		if !now.Before(v.until) {
			delete(s.cooling, k)
		}
	}
}

func (s *Service) clearCooling(key string) {
	s.mu.Lock()
	delete(s.cooling, key)
	s.mu.Unlock()
}

func (s *Service) bumpIdentityFail(key string, delta int, now time.Time) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneIdentityFailLocked(now)
	st := s.identFail[key]
	st.count += delta
	st.updated = now
	s.identFail[key] = st
	if len(s.identFail) > accountMapCapacity {
		s.evictOldestIdentityLocked()
	}
	return st.count
}

func (s *Service) pruneIdentityFailLocked(now time.Time) {
	for k, v := range s.identFail {
		if now.Sub(v.updated) > identFailTTL {
			delete(s.identFail, k)
		}
	}
}

func (s *Service) evictOldestIdentityLocked() {
	var oldestKey string
	var oldest time.Time
	for k, v := range s.identFail {
		if oldestKey == "" || v.updated.Before(oldest) {
			oldestKey, oldest = k, v.updated
		}
	}
	if oldestKey != "" {
		delete(s.identFail, oldestKey)
	}
}

func (s *Service) clearIdentityFail(key string) {
	s.mu.Lock()
	delete(s.identFail, key)
	delete(s.solverFail, key)
	s.mu.Unlock()
}

func (s *Service) solverBackoffUntil(key string, now time.Time) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.solverFail[key]
	if !ok {
		return time.Time{}, false
	}
	if !now.Before(st.next) {
		return time.Time{}, false
	}
	return st.next, true
}

func (s *Service) noteSolverFailure(key string, now time.Time) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.solverFail) >= accountMapCapacity {
		for k, st := range s.solverFail {
			if !now.Before(st.next) {
				delete(s.solverFail, k)
			}
		}
		if len(s.solverFail) >= accountMapCapacity {
			var oldestKey string
			var oldest time.Time
			for k, st := range s.solverFail {
				if oldestKey == "" || st.next.Before(oldest) {
					oldestKey, oldest = k, st.next
				}
			}
			delete(s.solverFail, oldestKey)
		}
	}
	st := s.solverFail[key]
	st.count++
	d := s.limits.CooldownBase
	for i := 1; i < st.count && d < s.limits.CooldownMax; i++ {
		d *= 2
	}
	if d > s.limits.CooldownMax {
		d = s.limits.CooldownMax
	}
	st.next = now.Add(d)
	s.solverFail[key] = st
	return st.next
}

func (s *Service) clearSolverFailure(key string) {
	s.mu.Lock()
	delete(s.solverFail, key)
	s.mu.Unlock()
}

func (s *Service) networkBackoffUntil(e *entry, now time.Time) (time.Time, bool) {
	if e.state.Status == broker.SessionOffline && e.state.OfflineReason == broker.OfflineNetwork &&
		e.state.NextRetryAt != nil && now.Before(*e.state.NextRetryAt) {
		return *e.state.NextRetryAt, true
	}
	return time.Time{}, false
}

func (s *Service) resetLoginFailure(ctx context.Context, key contract.AccountKey, now time.Time) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := s.st.ResetLoginFailure(rctx, key, now); err != nil {
		slog.Warn("reset login failure failed", "account_key", key, "error", err)
	}
}

func brokerErrKind(err error) (broker.ErrorKind, int, time.Duration) {
	var be *broker.BrokerError
	if errors.As(err, &be) {
		return be.Kind, be.LoginAttempts, be.RetryAfter
	}
	return broker.ErrOther, 0, 0
}

func (s *Service) cooldownFor(total int) time.Duration {
	if total < s.limits.LoginFailThreshold {
		return 0
	}
	steps := total / s.limits.LoginFailThreshold
	if steps < 1 {
		steps = 1
	}
	d := s.limits.CooldownBase
	for i := 1; i < steps; i++ {
		if d >= s.limits.CooldownMax/2 {
			d = s.limits.CooldownMax
			break
		}
		d *= 2
	}
	if d > s.limits.CooldownMax {
		d = s.limits.CooldownMax
	}
	return d
}

func (s *Service) handleLoginError(ctx context.Context, budgetKey string, existing store.AccountRow, found bool, loginErr error, now time.Time, auto bool, e *entry) error {
	kind, attempts, retryAfter := brokerErrKind(loginErr)
	switch kind {
	case broker.ErrAuthFailed, broker.ErrCaptchaFailed:
		if attempts <= 0 {
			attempts = 1
		}
		var total uint64
		var locked bool
		var persistErr error
		if found {
			pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			locked, total, persistErr = s.st.RecordLoginFailure(pctx, existing.AccountKey, attempts, uint64(s.limits.LoginHardLimit), now)
			cancel()
		} else {
			total = uint64(s.bumpIdentityFail(budgetKey, attempts, now))
		}
		if d := s.cooldownFor(int(total)); d > 0 {
			s.setCooling(budgetKey, now.Add(d))
			retryAfter = d
		}
		if found && total >= uint64(s.limits.LoginHardLimit) {
			locked = true
		}
		if e != nil {
			until := now.Add(s.limits.CooldownBase)
			e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineAuthFailed, NextRetryAt: &until}
		}
		_ = auto
		if persistErr != nil {
			s.setCooling(budgetKey, now.Add(s.limits.CooldownBase))
			return &BrokerUnavailableError{Reason: "login_budget_store", Err: persistErr}
		}
		return &LoginFailedError{Attempts: attempts, Locked: locked, Cause: loginErr}
	case broker.ErrCaptchaUnavailable:
		locked := false
		if found && attempts > 0 {
			pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			var total uint64
			var perr error
			locked, total, perr = s.st.RecordLoginFailure(pctx, existing.AccountKey, attempts, uint64(s.limits.LoginHardLimit), now)
			cancel()
			if perr != nil {
				s.setCooling(budgetKey, now.Add(s.limits.CooldownBase))
				if e != nil {
					until := now.Add(s.limits.CooldownBase)
					e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineSolverUnavailable, NextRetryAt: &until}
				}
				return &BrokerUnavailableError{Reason: "solver_unavailable", Err: perr}
			}
			if d := s.cooldownFor(int(total)); d > 0 {
				s.setCooling(budgetKey, now.Add(d))
			}
		}
		if locked {
			if e != nil {
				e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineAuthFailed}
			}
			return &LoginFailedError{Attempts: attempts, Locked: true, Cause: loginErr}
		}
		until := s.noteSolverFailure(budgetKey, now)
		if e != nil {
			e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineSolverUnavailable, NextRetryAt: &until}
		}
		return &BrokerUnavailableError{Reason: "solver_unavailable", Err: loginErr}
	case broker.ErrInvalidInput:
		if e != nil {
			e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineConfigError}
		}
		return &BrokerUnavailableError{Reason: "config_error", Err: loginErr}
	case broker.ErrRateLimited:
		if retryAfter <= 0 {
			retryAfter = time.Second
		}
		s.setCooling(budgetKey, now.Add(retryAfter))
		if e != nil {
			t := now.Add(retryAfter)
			e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineRateLimited, NextRetryAt: &t}
		}
		return &RateLimitError{RetryAfter: retryAfter}
	default:
		t := now.Add(s.limits.CooldownBase)
		s.setCooling(budgetKey, t)
		if e != nil {
			e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineNetwork, NextRetryAt: &t}
		}
		reason := "network"
		if kind != broker.ErrTransport && kind != broker.ErrOther {
			reason = "broker_unavailable"
		}
		return &BrokerUnavailableError{Reason: reason, Err: loginErr}
	}
}

func maxAttemptsAuto(failed uint64, threshold, hardLimit int) int {
	if failed >= uint64(hardLimit) {
		return 0
	}
	remainingM := hardLimit - int(failed)
	cycle := threshold - int(failed%uint64(threshold))
	if cycle <= 0 {
		cycle = threshold
	}
	n := 8
	if remainingM < n {
		n = remainingM
	}
	if cycle < n {
		n = cycle
	}
	if n < 1 {
		return 0
	}
	return n
}

// AutoLogin tries to log in an existing account. It is used by startup/recovery and lazy offline recovery.
func (s *Service) AutoLogin(ctx context.Context, key contract.AccountKey) (broker.SessionState, error) {
	unlock, err := s.lockFor(ctx, "acct:"+string(key))
	if err != nil {
		return broker.SessionState{Status: broker.SessionOffline}, err
	}
	defer unlock()
	e := s.entryFor(key)
	if e == nil {
		row, err := s.st.GetAccountByKey(ctx, key)
		if err != nil {
			return broker.SessionState{}, err
		}
		e = &entry{row: row, state: broker.SessionState{Status: broker.SessionOffline}}
		s.putEntry(e)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.state.Status == broker.SessionOnline && e.broker != nil {
		return e.state, nil
	}
	now := s.clk.Now().UTC()
	row, err := s.st.GetAccountByKey(ctx, key)
	if err != nil {
		return e.state, err
	}
	e.row = row
	if row.LoginLockedAt != nil {
		e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineAuthFailed}
		return e.state, &AccountOfflineError{Reason: broker.OfflineAuthFailed}
	}
	budgetKey := "acct:" + string(key)
	if until, ok := s.networkBackoffUntil(e, now); ok {
		e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineNetwork, NextRetryAt: &until}
		return e.state, &AccountOfflineError{Reason: broker.OfflineNetwork, NextRetryAt: &until}
	}
	if until, ok := s.coolingUntil(budgetKey, now); ok {
		e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineAuthFailed, NextRetryAt: &until}
		return e.state, &AccountOfflineError{Reason: broker.OfflineAuthFailed, NextRetryAt: &until}
	}
	if until, ok := s.solverBackoffUntil(budgetKey, now); ok {
		e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineSolverUnavailable, NextRetryAt: &until}
		return e.state, &AccountOfflineError{Reason: broker.OfflineSolverUnavailable, NextRetryAt: &until}
	}
	maxAttempts := maxAttemptsAuto(row.LoginFailedAttempts, s.limits.LoginFailThreshold, s.limits.LoginHardLimit)
	if maxAttempts <= 0 {
		e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineAuthFailed}
		return e.state, &AccountOfflineError{Reason: broker.OfflineAuthFailed}
	}
	sec, err := s.st.GetAccountSecret(ctx, key)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineDecryptFailed}
			return e.state, &AccountOfflineError{Reason: broker.OfflineDecryptFailed}
		}
		until := now.Add(s.limits.CooldownBase)
		e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineNetwork, NextRetryAt: &until}
		return e.state, &BrokerUnavailableError{Reason: "account_secret_store", Err: err}
	}
	cred, err := DecryptSecret(s.encKeys, row.BrokerType, key, sec.Ciphertext, sec.KeyID)
	if err != nil {
		e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineDecryptFailed}
		return e.state, &AccountOfflineError{Reason: broker.OfflineDecryptFailed}
	}
	cand, err := s.factory(row.BrokerType)
	if err != nil {
		e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineConfigError}
		return e.state, &BrokerUnavailableError{Reason: "broker_config", Err: err}
	}
	_, loginErr := cand.Login(ctx, broker.LoginRequest{Credential: cred, MaxAttempts: maxAttempts})
	if loginErr != nil {
		herr := s.handleLoginError(ctx, budgetKey, row, true, loginErr, now, true, e)
		// update next retry at on state if cooling
		if until, ok := s.coolingUntil(budgetKey, now); ok {
			e.state.NextRetryAt = &until
		}
		return e.state, herr
	}
	if row.LoginFailedAttempts > 0 || row.LoginLockedAt != nil {
		s.resetLoginFailure(ctx, key, now)
	}
	s.clearCooling(budgetKey)
	s.clearSolverFailure(budgetKey)
	e.broker = cand
	e.state = broker.SessionState{Status: broker.SessionOnline}
	e.row.LoginFailedAttempts = 0
	e.row.LoginLockedAt = nil
	return e.state, nil
}

// WithBroker executes fn under the account lock, ensuring an online broker and single retry on SessionExpired.
func (s *Service) WithBroker(ctx context.Context, key contract.AccountKey, fn func(broker.Broker) error) error {
	unlock, err := s.lockFor(ctx, "acct:"+string(key))
	if err != nil {
		return err
	}
	defer unlock()
	e := s.entryFor(key)
	if e == nil {
		row, err := s.st.GetAccountByKey(ctx, key)
		if err != nil {
			return err
		}
		e = &entry{row: row, state: broker.SessionState{Status: broker.SessionOffline}}
		s.putEntry(e)
	}
	e.mu.Lock()
	if e.state.Status != broker.SessionOnline || e.broker == nil {
		// release entry lock while AutoLogin takes it? AutoLogin locks entry; avoid recursive deadlock:
		// perform login inline using a helper that assumes e.mu is held.
		if err := s.loginEntryLocked(ctx, e, s.clk.Now().UTC()); err != nil {
			e.mu.Unlock()
			return err
		}
	}
	b := e.broker
	e.mu.Unlock()
	err = fn(b)
	if err == nil {
		return nil
	}
	var be *broker.BrokerError
	if errors.As(err, &be) {
		switch be.Kind {
		case broker.ErrSessionExpired:
			e.mu.Lock()
			e.broker = nil
			e.state = broker.SessionState{Status: broker.SessionOffline}
			lerr := s.loginEntryLocked(ctx, e, s.clk.Now().UTC())
			b = e.broker
			e.mu.Unlock()
			if lerr != nil {
				return lerr
			}
			if err2 := fn(b); err2 != nil {
				// If second attempt also SessionExpired, return error; account offline.
				var be2 *broker.BrokerError
				if errors.As(err2, &be2) && be2.Kind == broker.ErrSessionExpired {
					e.mu.Lock()
					e.broker = nil
					e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineNetwork}
					e.mu.Unlock()
				}
				return err2
			}
			return nil
		case broker.ErrAuthFailed:
			now := s.clk.Now().UTC()
			e.mu.Lock()
			e.broker = nil
			e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineAuthFailed}
			e.mu.Unlock()
			pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			_, _, rerr := s.st.RecordLoginFailure(pctx, key, s.limits.LoginHardLimit, uint64(s.limits.LoginHardLimit), now)
			cancel()
			if rerr != nil {
				s.setCooling("acct:"+string(key), now.Add(s.limits.CooldownBase))
			}
		case broker.ErrRateLimited:
			ra := be.RetryAfter
			if ra <= 0 {
				ra = time.Second
			}
			t := s.clk.Now().UTC().Add(ra)
			s.setCooling("acct:"+string(key), t)
			e.mu.Lock()
			e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineRateLimited, NextRetryAt: &t}
			// For read-only queries keep session? docs says account sets offline/rate_limited.
			e.broker = nil
			e.mu.Unlock()
		}
	}
	return err
}

// BrokerForRead returns the current online broker handle without triggering a
// login. Gate P read endpoints use it so client polling cannot consume login
// budget or race a new login; callers must verify account ownership first.
func (s *Service) BrokerForRead(ctx context.Context, key contract.AccountKey) (broker.Broker, error) {
	e := s.entryFor(key)
	if e == nil {
		if _, err := s.st.GetAccountByKey(ctx, key); err != nil {
			return nil, err
		}
		return nil, &AccountOfflineError{Reason: broker.OfflineNetwork}
	}
	e.mu.Lock()
	state := e.state
	b := e.broker
	e.mu.Unlock()
	if state.Status != broker.SessionOnline || b == nil {
		reason := state.OfflineReason
		if reason == "" {
			reason = broker.OfflineNetwork
		}
		return nil, &AccountOfflineError{Reason: reason, NextRetryAt: state.NextRetryAt}
	}
	return b, nil
}

// loginEntryLocked performs login while e.mu is held.
func (s *Service) loginEntryLocked(ctx context.Context, e *entry, now time.Time) error {
	key := e.row.AccountKey
	row, err := s.st.GetAccountByKey(ctx, key)
	if err != nil {
		return err
	}
	e.row = row
	if row.LoginLockedAt != nil {
		e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineAuthFailed}
		return &AccountOfflineError{Reason: broker.OfflineAuthFailed}
	}
	budgetKey := "acct:" + string(key)
	if until, ok := s.networkBackoffUntil(e, now); ok {
		e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineNetwork, NextRetryAt: &until}
		return &AccountOfflineError{Reason: broker.OfflineNetwork, NextRetryAt: &until}
	}
	if until, ok := s.coolingUntil(budgetKey, now); ok {
		e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineAuthFailed, NextRetryAt: &until}
		return &AccountOfflineError{Reason: broker.OfflineAuthFailed, NextRetryAt: &until}
	}
	if until, ok := s.solverBackoffUntil(budgetKey, now); ok {
		e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineSolverUnavailable, NextRetryAt: &until}
		return &AccountOfflineError{Reason: broker.OfflineSolverUnavailable, NextRetryAt: &until}
	}
	maxAttempts := maxAttemptsAuto(row.LoginFailedAttempts, s.limits.LoginFailThreshold, s.limits.LoginHardLimit)
	if maxAttempts <= 0 {
		e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineAuthFailed}
		return &AccountOfflineError{Reason: broker.OfflineAuthFailed}
	}
	sec, err := s.st.GetAccountSecret(ctx, key)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineDecryptFailed}
			return &AccountOfflineError{Reason: broker.OfflineDecryptFailed}
		}
		until := now.Add(s.limits.CooldownBase)
		e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineNetwork, NextRetryAt: &until}
		return &BrokerUnavailableError{Reason: "account_secret_store", Err: err}
	}
	cred, err := DecryptSecret(s.encKeys, row.BrokerType, key, sec.Ciphertext, sec.KeyID)
	if err != nil {
		e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineDecryptFailed}
		return &AccountOfflineError{Reason: broker.OfflineDecryptFailed}
	}
	cand, err := s.factory(row.BrokerType)
	if err != nil {
		e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineConfigError}
		return &BrokerUnavailableError{Reason: "broker_config", Err: err}
	}
	_, loginErr := cand.Login(ctx, broker.LoginRequest{Credential: cred, MaxAttempts: maxAttempts})
	if loginErr != nil {
		herr := s.handleLoginError(ctx, budgetKey, row, true, loginErr, now, true, e)
		if until, ok := s.coolingUntil(budgetKey, now); ok {
			e.state.NextRetryAt = &until
		}
		return herr
	}
	if row.LoginFailedAttempts > 0 || row.LoginLockedAt != nil {
		s.resetLoginFailure(ctx, key, now)
	}
	s.clearCooling(budgetKey)
	s.clearSolverFailure(budgetKey)
	e.broker = cand
	e.state = broker.SessionState{Status: broker.SessionOnline}
	e.row.LoginFailedAttempts = 0
	e.row.LoginLockedAt = nil
	return nil
}

// ReauthenticateInCallback re-logs in while invoked from an account.WithBroker callback
// (used by engine on SessionExpired during submit/cancel); It locks the entry itself.
func (s *Service) ReauthenticateInCallback(ctx context.Context, key contract.AccountKey) (broker.Broker, error) {
	e := s.entryFor(key)
	if e == nil {
		row, err := s.st.GetAccountByKey(ctx, key)
		if err != nil {
			return nil, err
		}
		e = &entry{row: row, state: broker.SessionState{Status: broker.SessionOffline}}
		s.putEntry(e)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.state = broker.SessionState{Status: broker.SessionOffline}
	if err := s.loginEntryLocked(ctx, e, s.clk.Now().UTC()); err != nil {
		return nil, err
	}
	return e.broker, nil
}

// RenewAccount proactively renews an online account session. Offline or unloaded accounts are skipped.
func (s *Service) RenewAccount(ctx context.Context, key contract.AccountKey) error {
	unlock, err := s.lockFor(ctx, "acct:"+string(key))
	if err != nil {
		return err
	}
	defer unlock()
	e := s.entryFor(key)
	if e == nil {
		return nil
	}
	e.mu.Lock()
	if e.state.Status != broker.SessionOnline || e.broker == nil {
		e.mu.Unlock()
		return nil
	}
	b := e.broker
	if !b.Capabilities().HasSession {
		e.mu.Unlock()
		return nil
	}
	now := s.clk.Now().UTC()
	row, err := s.st.GetAccountByKey(ctx, key)
	if err != nil {
		e.mu.Unlock()
		return err
	}
	e.row = row
	budgetKey := "acct:" + string(key)
	if row.LoginLockedAt != nil {
		e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineAuthFailed}
		e.mu.Unlock()
		return &AccountOfflineError{Reason: broker.OfflineAuthFailed}
	}
	if until, ok := s.networkBackoffUntil(e, now); ok {
		e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineNetwork, NextRetryAt: &until}
		e.mu.Unlock()
		return &AccountOfflineError{Reason: broker.OfflineNetwork, NextRetryAt: &until}
	}
	if until, ok := s.coolingUntil(budgetKey, now); ok {
		reason := e.state.OfflineReason
		if reason == "" {
			reason = broker.OfflineAuthFailed
		}
		e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: reason, NextRetryAt: &until}
		e.mu.Unlock()
		return &AccountOfflineError{Reason: reason, NextRetryAt: &until}
	}
	if until, ok := s.solverBackoffUntil(budgetKey, now); ok {
		e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineSolverUnavailable, NextRetryAt: &until}
		e.mu.Unlock()
		return &AccountOfflineError{Reason: broker.OfflineSolverUnavailable, NextRetryAt: &until}
	}
	maxAttempts := maxAttemptsAuto(row.LoginFailedAttempts, s.limits.LoginFailThreshold, s.limits.LoginHardLimit)
	if maxAttempts <= 0 {
		e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineAuthFailed}
		e.mu.Unlock()
		return &AccountOfflineError{Reason: broker.OfflineAuthFailed}
	}
	e.mu.Unlock()

	state, renewErr := b.Renew(ctx, broker.RenewRequest{MaxAttempts: maxAttempts})

	e.mu.Lock()
	defer e.mu.Unlock()
	if renewErr != nil {
		errNow := s.clk.Now().UTC()
		herr := s.handleLoginError(ctx, budgetKey, row, true, renewErr, errNow, false, e)
		if until, ok := s.coolingUntil(budgetKey, errNow); ok {
			e.state.NextRetryAt = &until
		}
		return herr
	}
	if row.LoginFailedAttempts > 0 || row.LoginLockedAt != nil {
		s.resetLoginFailure(ctx, key, s.clk.Now().UTC())
	}
	s.clearCooling(budgetKey)
	s.clearSolverFailure(budgetKey)
	if state.Status == "" {
		state = broker.SessionState{Status: broker.SessionOnline}
	}
	e.state = state
	e.row.LoginFailedAttempts = 0
	e.row.LoginLockedAt = nil
	return nil
}

// ReencryptAll performs CAS re-encryption from one key_id to another (used by pactum rekey).
type RekeyReport struct {
	Scanned int
	Changed int
	Skipped int
	Failed  int
	LastKey contract.AccountKey
}

func (s *Service) ReencryptAll(ctx context.Context, fromKeyID, toKeyID string, batch int, now time.Time) (RekeyReport, error) {
	var rep RekeyReport
	if !s.encKeys.Has(fromKeyID) || !s.encKeys.Has(toKeyID) {
		return rep, fmt.Errorf("key id not in keyring")
	}
	after := contract.AccountKey("")
	for {
		items, err := s.st.ListAccountSecretsAfter(ctx, after, batch)
		if err != nil {
			return rep, err
		}
		if len(items) == 0 {
			break
		}
		for _, it := range items {
			after = it.AccountKey
			rep.Scanned++
			if it.KeyID != fromKeyID {
				continue
			}
			row, err := s.st.GetAccountByKey(ctx, it.AccountKey)
			if err != nil {
				rep.Failed++
				continue
			}
			cred, err := DecryptSecret(s.encKeys, row.BrokerType, it.AccountKey, it.Ciphertext, it.KeyID)
			if err != nil {
				rep.Failed++
				continue
			}
			// encrypt with specific target key
			kr := &Keyring{keys: map[string][32]byte{}, defaultID: toKeyID}
			if k, ok := s.encKeys.Key(toKeyID); ok {
				kr.keys[toKeyID] = k
			}
			newCipher, kid, err := EncryptSecret(kr, row.BrokerType, it.AccountKey, cred)
			if err != nil {
				rep.Failed++
				continue
			}
			changed, err := s.st.ReencryptSecret(ctx, it.AccountKey, it.Ciphertext, newCipher, fromKeyID, kid, now)
			if err != nil {
				rep.Failed++
				continue
			}
			if changed {
				rep.Changed++
			} else {
				rep.Skipped++
			}
		}
	}
	rep.LastKey = after
	return rep, nil
}

// Helper for CLI/tests: random key generation.
func GenerateSecretKey() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64Encode(b[:]), nil
}

func base64Encode(b []byte) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	out := make([]byte, 0, (len(b)+2)/3*4)
	for i := 0; i < len(b); i += 3 {
		var n uint32
		rem := len(b) - i
		n = uint32(b[i]) << 16
		if rem > 1 {
			n |= uint32(b[i+1]) << 8
		}
		if rem > 2 {
			n |= uint32(b[i+2])
		}
		out = append(out, alphabet[(n>>18)&63], alphabet[(n>>12)&63])
		if rem > 1 {
			out = append(out, alphabet[(n>>6)&63])
		} else {
			out = append(out, '=')
		}
		if rem > 2 {
			out = append(out, alphabet[n&63])
		} else {
			out = append(out, '=')
		}
	}
	return string(out)
}

var _ = math.MaxInt64
