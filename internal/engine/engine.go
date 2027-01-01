package engine

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/account"
	"github.com/zsmatrix62/rs-pactum/internal/clock"
	"github.com/zsmatrix62/rs-pactum/internal/config"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/market"
	"github.com/zsmatrix62/rs-pactum/internal/store"
)

var (
	ErrCalendarUnavailable = errors.New("trading calendar unavailable")
)

type Engine struct {
	st         *store.Store
	acct       *account.Service
	quotes     market.QuoteSource
	calendar   market.CalendarSource
	clk        clock.Clock
	cfg        config.EngineConfig
	log        *slog.Logger
	ready      atomic.Bool
	cancel     context.CancelFunc
	rootCtx    context.Context
	wg         sync.WaitGroup
	recoverMu  sync.Mutex
	recovered  map[contract.AccountKey]bool
	recovering map[contract.AccountKey]bool
	hooks      *hooks
}

func New(st *store.Store, acct *account.Service, quotes market.QuoteSource, cal market.CalendarSource, clk clock.Clock, cfg config.EngineConfig, log *slog.Logger) *Engine {
	if clk == nil {
		clk = clock.System()
	}
	if log == nil {
		log = slog.Default()
	}
	return &Engine{st: st, acct: acct, quotes: quotes, calendar: cal, clk: clk, cfg: cfg, log: log, recovered: map[contract.AccountKey]bool{}, recovering: map[contract.AccountKey]bool{}}
}

func (e *Engine) rootContext() context.Context {
	if e.rootCtx != nil {
		return e.rootCtx
	}
	return context.Background()
}

func (e *Engine) safeGo(name string, fn func()) {
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		defer func() {
			if v := recover(); v != nil {
				buf := make([]byte, 4096)
				n := runtime.Stack(buf, false)
				e.log.Error("goroutine panic recovered", "goroutine", name, "panic_type", fmt.Sprintf("%T", v), "stack", strings.TrimSpace(string(buf[:n])))
			}
		}()
		fn()
	}()
}

func NewID(prefix string) (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s_%x", prefix, b[:]), nil
}

func (e *Engine) Ready() bool { return e.ready.Load() }

func (e *Engine) SetReady(v bool) { e.ready.Store(v) }

func (e *Engine) Store() *store.Store { return e.st }

func (e *Engine) Clock() clock.Clock { return e.clk }

func (e *Engine) Config() config.EngineConfig { return e.cfg }

func (e *Engine) isRecovered(key contract.AccountKey) bool {
	e.recoverMu.Lock()
	defer e.recoverMu.Unlock()
	return e.recovered[key]
}

func (e *Engine) markRecovered(key contract.AccountKey) {
	e.recoverMu.Lock()
	e.recovered[key] = true
	e.recoverMu.Unlock()
}

func (e *Engine) resetRecovered(key contract.AccountKey) {
	e.recoverMu.Lock()
	delete(e.recovered, key)
	e.recoverMu.Unlock()
}

func (e *Engine) beginRecovery(key contract.AccountKey) bool {
	e.recoverMu.Lock()
	defer e.recoverMu.Unlock()
	if e.recovering[key] {
		return false
	}
	e.recovering[key] = true
	return true
}

func (e *Engine) endRecovery(key contract.AccountKey) {
	e.recoverMu.Lock()
	delete(e.recovering, key)
	e.recoverMu.Unlock()
}

// AccountReady reconciles a newly created or reopened account and marks it recovered.
func (e *Engine) AccountReady(ctx context.Context, key contract.AccountKey) error {
	ctx = e.withHooks(ctx)
	e.resetRecovered(key)
	if err := e.reconcileAccountStartup(ctx, key); err != nil {
		return err
	}
	e.sweepTerminalCancels(ctx, key)
	e.dispatchQueuedForAccount(ctx, key, true)
	e.markRecovered(key)
	return nil
}

// WaitRecovered waits until an account has completed startup recovery or timeout expires.
func (e *Engine) WaitRecovered(key contract.AccountKey, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if e.isRecovered(key) {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return e.isRecovered(key)
}

func (e *Engine) calendarAvailable(ctx context.Context, now time.Time) (bool, error) {
	meta, err := e.st.CalendarMeta(ctx)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	today := market.BeijingDate(now)
	nextDay := market.DateOnly(now).AddDate(0, 0, 1)
	next := market.BeijingDate(nextDay)
	if meta.RangeStart == "" || meta.RangeEnd == "" {
		return false, nil
	}
	if today < meta.RangeStart || next > meta.RangeEnd {
		return false, nil
	}
	hasNext, err := e.st.HasTradingDayOnOrAfter(ctx, nextDay)
	if err != nil {
		return false, err
	}
	return hasNext, nil
}

func calendarLookbackStart(now time.Time) time.Time {
	year := now.In(market.BeijingLocation()).Year()
	// Keep three prior years so stats lookbacks up to 500 trading days are
	// fully covered even at the start of a calendar year.
	return time.Date(year-3, 1, 1, 0, 0, 0, 0, market.BeijingLocation())
}

func (e *Engine) RefreshCalendar(ctx context.Context) error {
	now := e.clk.Now()
	year := now.In(market.BeijingLocation()).Year()
	start := calendarLookbackStart(now)
	end := time.Date(year+1, 12, 31, 0, 0, 0, 0, market.BeijingLocation())
	days, err := e.calendar.TradingDays(ctx, start, end)
	if err != nil {
		return err
	}
	if len(days) == 0 {
		return errors.New("calendar source returned no days")
	}
	return e.st.ReplaceCalendar(ctx, days, start, end, now.UTC())
}

func (e *Engine) ensureCalendar(ctx context.Context) error {
	now := e.clk.Now()
	ok, err := e.calendarAvailable(ctx, now)
	if err != nil {
		return err
	}
	needsDaily := false
	if ok {
		meta, merr := e.st.CalendarMeta(ctx)
		if merr != nil {
			if !errors.Is(merr, store.ErrNotFound) {
				return merr
			}
			needsDaily = true
		} else if meta.RefreshedAt.Before(e.lastCalendarRefreshTarget(now)) {
			needsDaily = true
		} else if meta.RangeStart > market.BeijingDate(calendarLookbackStart(now)) {
			needsDaily = true
		}
	}
	if ok && !needsDaily {
		return nil
	}
	if err := e.RefreshCalendar(ctx); err != nil {
		return err
	}
	ok, err = e.calendarAvailable(ctx, e.clk.Now())
	if err != nil {
		return err
	}
	if !ok {
		return ErrCalendarUnavailable
	}
	return nil
}

func (e *Engine) calendarRefreshHourMinute() (int, int) {
	raw := e.cfg.CalendarRefreshAt
	if raw == "" {
		raw = "08:30"
	}
	var h, m int
	if _, err := fmt.Sscanf(raw, "%d:%d", &h, &m); err != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 8, 30
	}
	return h, m
}

func (e *Engine) calendarRefreshAtFor(year int, month time.Month, day int) time.Time {
	h, m := e.calendarRefreshHourMinute()
	return time.Date(year, month, day, h, m, 0, 0, market.BeijingLocation())
}

// lastCalendarRefreshTarget returns the most recent scheduled refresh instant at or before now.
func (e *Engine) lastCalendarRefreshTarget(now time.Time) time.Time {
	local := now.In(market.BeijingLocation())
	target := e.calendarRefreshAtFor(local.Year(), local.Month(), local.Day())
	if now.Before(target) {
		prev := local.AddDate(0, 0, -1)
		target = e.calendarRefreshAtFor(prev.Year(), prev.Month(), prev.Day())
	}
	return target
}

func (e *Engine) nextCalendarRefreshTarget(now time.Time) time.Time {
	local := now.In(market.BeijingLocation())
	target := e.calendarRefreshAtFor(local.Year(), local.Month(), local.Day())
	if !now.Before(target) {
		next := local.AddDate(0, 0, 1)
		target = e.calendarRefreshAtFor(next.Year(), next.Month(), next.Day())
	}
	return target
}

func (e *Engine) CreateContract(ctx context.Context, callerID contract.CallerID, spec contract.Spec) (store.CreateResult, error) {
	ctx = e.withHooks(ctx)
	now := e.clk.Now().UTC()
	if _, err := e.acct.GetAccountRow(ctx, callerID, spec.AccountKey); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.CreateResult{}, store.ErrNotFound
		}
		return store.CreateResult{}, err
	}
	fp, err := contract.ComputeFingerprint(spec, contract.FingerprintVersion1)
	if err != nil {
		return store.CreateResult{}, err
	}
	// Idempotent replay/conflict check precedes create-time/calendar validation so a
	// retried create remains replayable after valid_until or during calendar outage.
	if replay, found, err := e.st.LookupContractReplay(ctx, callerID, spec, fp); err != nil {
		return store.CreateResult{}, err
	} else if found {
		return replay, nil
	}
	if err := contract.ValidateCreateTime(spec, now); err != nil {
		return store.CreateResult{}, err
	}
	if len(spec.Symbol) >= 2 && string(spec.Symbol)[len(spec.Symbol)-2:] == "BJ" {
		return store.CreateResult{}, contract.FieldErrorf("symbol", "BJ symbols are not supported in this version")
	}
	ok, err := e.calendarAvailable(ctx, now)
	if err != nil {
		return store.CreateResult{}, err
	}
	if !ok {
		return store.CreateResult{}, ErrCalendarUnavailable
	}
	id, err := NewID("ctr")
	if err != nil {
		return store.CreateResult{}, err
	}
	return e.st.CreateContract(ctx, store.NewContract{
		CallerID: callerID, ContractID: contract.ContractID(id), Spec: spec, Fingerprint: fp,
		FingerprintVersion: contract.FingerprintVersion1, Now: now,
	})
}

func (e *Engine) GetContract(ctx context.Context, callerID contract.CallerID, contractID contract.ContractID) (contract.Contract, error) {
	return e.st.GetContract(ctx, callerID, contractID)
}

func (e *Engine) ListContracts(ctx context.Context, callerID contract.CallerID, f store.ContractFilter, cursor string, limit int) ([]contract.Contract, string, error) {
	return e.st.ListContracts(ctx, callerID, f, cursor, limit)
}

func (e *Engine) ListOrders(ctx context.Context, callerID contract.CallerID, contractID contract.ContractID) ([]store.OrderRow, error) {
	return e.st.ListOrders(ctx, callerID, contractID)
}

func (e *Engine) ListEvents(ctx context.Context, callerID contract.CallerID, after string, limit int, filter store.EventFilter) (store.EventRowPage, error) {
	var afterSeq *uint64
	if after != "" {
		seq, err := store.ParseEventCursor(after)
		if err != nil {
			return store.EventRowPage{}, err
		}
		afterSeq = &seq
	}
	return e.st.ListEvents(ctx, callerID, afterSeq, limit, filter)
}

func (e *Engine) isSupportedSymbol(s contract.Symbol) bool {
	if len(s) < 3 {
		return false
	}
	return s[len(s)-3:] == ".SH" || s[len(s)-3:] == ".SZ"
}

func directionMatches(t contract.ContractType, kind contract.SignalKind) bool {
	for _, d := range t.Directions() {
		if string(d) == string(kind) {
			return true
		}
	}
	return false
}
