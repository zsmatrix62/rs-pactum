package account

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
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

type Service struct {
	st        *store.Store
	encKeys   *Keyring
	fpKeys    *Keyring
	clk       clock.Clock
	factory   Factory
	limits    Limits
	mu        sync.Mutex
	entries   map[contract.AccountKey]*entry
	locks     map[string]*sync.Mutex
	cooling   map[string]coolingState
	identFail map[string]int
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
		entries: map[contract.AccountKey]*entry{}, locks: map[string]*sync.Mutex{}, cooling: map[string]coolingState{}, identFail: map[string]int{}}
}

func (s *Service) lockFor(key string) func() {
	s.mu.Lock()
	m, ok := s.locks[key]
	if !ok {
		m = &sync.Mutex{}
		s.locks[key] = m
	}
	s.mu.Unlock()
	m.Lock()
	return m.Unlock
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
		e := &entry{row: row, state: broker.SessionState{Status: broker.SessionOffline}}
		if row.LoginLockedAt != nil {
			e.state.OfflineReason = broker.OfflineAuthFailed
		}
		s.putEntry(e)
	}
	return rows, nil
}

func (s *Service) GetAccountRow(ctx context.Context, callerID contract.CallerID, key contract.AccountKey) (store.AccountRow, error) {
	if e := s.entryFor(key); e != nil && e.row.CallerID == callerID {
		return e.row, nil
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
	lockKey := "new:" + string(brokerType) + ":" + fpHex(s.fpKeys, brokerType, identity)
	if found {
		lockKey = "acct:" + string(existing.AccountKey)
	}
	unlock := s.lockFor(lockKey)
	defer unlock()

	// Re-check after acquiring identity/account lock.
	existing2, found2, err := s.lookupByIdentity(ctx, brokerType, identity)
	if err != nil {
		return store.AccountRow{}, false, err
	}
	if found2 {
		if existing2.CallerID != callerID {
			return store.AccountRow{}, false, store.ErrAccountConflict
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
	s.cooling[key] = coolingState{until: until}
	s.mu.Unlock()
}

func (s *Service) clearCooling(key string) {
	s.mu.Lock()
	delete(s.cooling, key)
	s.mu.Unlock()
}

func (s *Service) clearIdentityFail(key string) {
	s.mu.Lock()
	delete(s.identFail, key)
	s.mu.Unlock()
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
		if found {
			locked, total, _ = s.st.RecordLoginFailure(ctx, existing.AccountKey, attempts, uint64(s.limits.LoginHardLimit), now)
		} else {
			s.mu.Lock()
			s.identFail[budgetKey] += attempts
			total = uint64(s.identFail[budgetKey])
			s.mu.Unlock()
		}
		if d := s.cooldownFor(int(total)); d > 0 {
			s.setCooling(budgetKey, now.Add(d))
			retryAfter = d
		}
		if found && total >= uint64(s.limits.LoginHardLimit) {
			locked = true
		}
		if e != nil {
			e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineAuthFailed}
		}
		_ = auto
		return &LoginFailedError{Attempts: attempts, Locked: locked, Cause: loginErr}
	case broker.ErrCaptchaUnavailable:
		locked := false
		if found {
			if attempts > 0 {
				var total uint64
				locked, total, _ = s.st.RecordLoginFailure(ctx, existing.AccountKey, attempts, uint64(s.limits.LoginHardLimit), now)
				if d := s.cooldownFor(int(total)); d > 0 {
					s.setCooling(budgetKey, now.Add(d))
				}
			}
		}
		if e != nil {
			reason := broker.OfflineSolverUnavailable
			if locked {
				reason = broker.OfflineAuthFailed
			}
			e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: reason}
		}
		if locked {
			return &LoginFailedError{Attempts: attempts, Locked: true, Cause: loginErr}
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
		if e != nil {
			t := now.Add(s.limits.CooldownBase)
			e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineNetwork, NextRetryAt: &t}
		}
		if kind == broker.ErrSessionExpired {
			// fall through as unavailable
		}
		return &BrokerUnavailableError{Reason: "broker_unavailable", Err: loginErr}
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
	e := s.entryFor(key)
	if e == nil {
		row, err := s.st.GetAccountByKey(ctx, key)
		if err != nil {
			return broker.SessionState{}, err
		}
		e = &entry{row: row, state: broker.SessionState{Status: broker.SessionOffline}}
		s.putEntry(e)
	}
	unlock := s.lockFor("acct:" + string(key))
	defer unlock()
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
	if until, ok := s.coolingUntil(budgetKey, now); ok {
		e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineAuthFailed, NextRetryAt: &until}
		return e.state, &AccountOfflineError{Reason: broker.OfflineAuthFailed, NextRetryAt: &until}
	}
	maxAttempts := maxAttemptsAuto(row.LoginFailedAttempts, s.limits.LoginFailThreshold, s.limits.LoginHardLimit)
	if maxAttempts <= 0 {
		e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineAuthFailed}
		return e.state, &AccountOfflineError{Reason: broker.OfflineAuthFailed}
	}
	sec, err := s.st.GetAccountSecret(ctx, key)
	if err != nil {
		e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineDecryptFailed}
		return e.state, &AccountOfflineError{Reason: broker.OfflineDecryptFailed}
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
		_ = s.st.ResetLoginFailure(ctx, key, now)
	}
	s.clearCooling(budgetKey)
	e.broker = cand
	e.state = broker.SessionState{Status: broker.SessionOnline}
	e.row.LoginFailedAttempts = 0
	e.row.LoginLockedAt = nil
	return e.state, nil
}

// WithBroker executes fn under the account lock, ensuring an online broker and single retry on SessionExpired.
func (s *Service) WithBroker(ctx context.Context, key contract.AccountKey, fn func(broker.Broker) error) error {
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
	defer e.mu.Unlock()
	now := s.clk.Now().UTC()
	if e.state.Status != broker.SessionOnline || e.broker == nil {
		// release entry lock while AutoLogin takes it? AutoLogin locks entry; avoid recursive deadlock:
		// perform login inline using a helper that assumes e.mu is held.
		if err := s.loginEntryLocked(ctx, e, now); err != nil {
			return err
		}
	}
	err := fn(e.broker)
	if err == nil {
		return nil
	}
	var be *broker.BrokerError
	if errors.As(err, &be) {
		switch be.Kind {
		case broker.ErrSessionExpired:
			e.broker = nil
			e.state = broker.SessionState{Status: broker.SessionOffline}
			if lerr := s.loginEntryLocked(ctx, e, now); lerr != nil {
				return lerr
			}
			if err2 := fn(e.broker); err2 != nil {
				// If second attempt also SessionExpired, return error; account offline.
				var be2 *broker.BrokerError
				if errors.As(err2, &be2) && be2.Kind == broker.ErrSessionExpired {
					e.broker = nil
					e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineNetwork}
				}
				return err2
			}
			return nil
		case broker.ErrAuthFailed:
			e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineAuthFailed}
			_, _, _ = s.st.RecordLoginFailure(ctx, key, s.limits.LoginHardLimit, uint64(s.limits.LoginHardLimit), now)
		case broker.ErrRateLimited:
			ra := be.RetryAfter
			if ra <= 0 {
				ra = time.Second
			}
			t := now.Add(ra)
			e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineRateLimited, NextRetryAt: &t}
			// For read-only queries keep session? docs says account sets offline/rate_limited.
			e.broker = nil
		}
	}
	return err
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
	if until, ok := s.coolingUntil(budgetKey, now); ok {
		e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineAuthFailed, NextRetryAt: &until}
		return &AccountOfflineError{Reason: broker.OfflineAuthFailed, NextRetryAt: &until}
	}
	maxAttempts := maxAttemptsAuto(row.LoginFailedAttempts, s.limits.LoginFailThreshold, s.limits.LoginHardLimit)
	if maxAttempts <= 0 {
		e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineAuthFailed}
		return &AccountOfflineError{Reason: broker.OfflineAuthFailed}
	}
	sec, err := s.st.GetAccountSecret(ctx, key)
	if err != nil {
		e.state = broker.SessionState{Status: broker.SessionOffline, OfflineReason: broker.OfflineDecryptFailed}
		return &AccountOfflineError{Reason: broker.OfflineDecryptFailed}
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
		_ = s.st.ResetLoginFailure(ctx, key, now)
	}
	s.clearCooling(budgetKey)
	e.broker = cand
	e.state = broker.SessionState{Status: broker.SessionOnline}
	e.row.LoginFailedAttempts = 0
	e.row.LoginLockedAt = nil
	return nil
}

// ReauthenticateInCallback re-logs in while the caller already holds the account entry lock
// (used by engine inside account.WithBroker on SessionExpired during submit/cancel).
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
	e.state = broker.SessionState{Status: broker.SessionOffline}
	if err := s.loginEntryLocked(ctx, e, s.clk.Now().UTC()); err != nil {
		return nil, err
	}
	return e.broker, nil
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
