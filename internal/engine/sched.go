package engine

import (
	"context"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
	"github.com/zsmatrix62/rs-pactum/internal/store"
)

// Start loads account state, launches background recovery and scheduler loops, and marks ready.
func (e *Engine) Start(parent context.Context) error {
	rows, err := e.acct.LoadAccounts(parent)
	if err != nil {
		return err
	}
	runCtx, cancel := context.WithCancel(parent)
	e.cancel = cancel
	e.rootCtx = runCtx
	e.ready.Store(true)
	e.safeGo("recover_initial", func() { e.recoverInitial(runCtx, rows) })
	e.safeGo("recover", func() { e.recoverLoop(runCtx) })
	e.safeGo("calendar", func() { e.calendarLoop(runCtx) })
	e.safeGo("scan", func() { e.scanLoop(runCtx) })
	e.safeGo("order_poll", func() { e.orderPollLoop(runCtx) })
	e.safeGo("unknown_poll", func() { e.unknownPollLoop(runCtx) })
	e.safeGo("closing", func() { e.closingLoop(runCtx) })
	return nil
}

func (e *Engine) Stop() {
	if e.cancel != nil {
		e.cancel()
	}
	e.ready.Store(false)
	e.wg.Wait()
}

func (e *Engine) recoverInitial(ctx context.Context, rows []storeAccountRow) {
	for _, row := range rows {
		if ctx.Err() != nil {
			return
		}
		if row.LoginLockedAt != nil || e.isRecovered(row.AccountKey) {
			continue
		}
		e.recoverAccount(ctx, row.AccountKey)
	}
}

func (e *Engine) recoverLoop(ctx context.Context) {
	ticker := e.clk.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C():
			accounts, err := e.st.ListStartupAccounts(ctx)
			if err != nil {
				continue
			}
			for _, row := range accounts {
				if row.LoginLockedAt != nil {
					continue
				}
				if e.isRecovered(row.AccountKey) {
					continue
				}
				st := e.acct.State(row.AccountKey)
				if st.NextRetryAt != nil && e.clk.Now().Before(*st.NextRetryAt) {
					continue
				}
				if st.Status == broker.SessionOnline {
					if !e.beginRecovery(row.AccountKey) {
						continue
					}
					err := e.reconcileAccountStartup(ctx, row.AccountKey)
					if err != nil {
						e.endRecovery(row.AccountKey)
						e.log.Warn("startup reconcile retry failed", "account_key", row.AccountKey, "error", err)
						continue
					}
					e.sweepTerminalCancels(ctx, row.AccountKey)
					e.dispatchQueuedForAccount(ctx, row.AccountKey, true)
					e.markRecovered(row.AccountKey)
					e.endRecovery(row.AccountKey)
					continue
				}
				switch st.OfflineReason {
				case broker.OfflineDecryptFailed, broker.OfflineConfigError:
					continue
				}
				e.recoverAccount(ctx, row.AccountKey)
			}
		}
	}
}

// storeAccountRow alias avoids importing store in signature helper only.
type storeAccountRow = store.AccountRow

func (e *Engine) calendarLoop(ctx context.Context) {
	retry := e.cfg.CalendarRetry.D()
	if retry <= 0 {
		retry = 5 * time.Minute
	}
	for {
		if ctx.Err() != nil {
			return
		}
		if err := e.ensureCalendar(ctx); err != nil {
			e.log.Warn("calendar refresh failed", "error", err, "retry_in", retry)
			select {
			case <-ctx.Done():
				return
			case <-e.clk.After(retry):
			}
			continue
		}
		wait := e.nextCalendarRefreshTarget(e.clk.Now()).Sub(e.clk.Now())
		if wait < time.Second {
			wait = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-e.clk.After(wait):
		}
	}
}

func (e *Engine) scanLoop(ctx context.Context) {
	interval := e.cfg.ScanInterval.D()
	if interval <= 0 {
		interval = 5 * time.Second
	}
	ticker := e.clk.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C():
			e.ScanOnce(ctx)
		}
	}
}

func (e *Engine) orderPollLoop(ctx context.Context) {
	interval := e.cfg.OrderPollInterval.D()
	if interval <= 0 {
		interval = time.Second
	}
	ticker := e.clk.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C():
			e.PollOrdersOnce(ctx)
		}
	}
}

func (e *Engine) unknownPollLoop(ctx context.Context) {
	interval := e.cfg.UnknownPollInterval.D()
	if interval <= 0 {
		interval = 15 * time.Second
	}
	ticker := e.clk.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C():
			e.PollUnknownOnce(ctx)
		}
	}
}

func (e *Engine) closingLoop(ctx context.Context) {
	ticker := e.clk.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C():
			e.ClosingReconcileOnce(ctx)
		}
	}
}
