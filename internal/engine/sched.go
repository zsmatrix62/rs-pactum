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
	e.ready.Store(true)
	e.wg.Add(6)
	go func() { defer e.wg.Done(); e.recoverLoop(runCtx, rows) }()
	go func() { defer e.wg.Done(); e.calendarLoop(runCtx) }()
	go func() { defer e.wg.Done(); e.scanLoop(runCtx) }()
	go func() { defer e.wg.Done(); e.orderPollLoop(runCtx) }()
	go func() { defer e.wg.Done(); e.unknownPollLoop(runCtx) }()
	go func() { defer e.wg.Done(); e.closingLoop(runCtx) }()
	return nil
}

func (e *Engine) Stop() {
	if e.cancel != nil {
		e.cancel()
	}
	e.ready.Store(false)
	e.wg.Wait()
}

func (e *Engine) recoverLoop(ctx context.Context, rows []storeAccountRow) {
	for _, row := range rows {
		if ctx.Err() != nil {
			return
		}
		if row.LoginLockedAt != nil {
			e.markRecovered(row.AccountKey)
			continue
		}
		e.recoverAccount(ctx, row.AccountKey)
	}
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
				st := e.acct.State(row.AccountKey)
				if st.Status == broker.SessionOnline {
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
		// Check periodically and refresh when coverage becomes insufficient (e.g. next year rollover).
		ticker := e.clk.NewTicker(time.Hour)
		select {
		case <-ctx.Done():
			ticker.Stop()
			return
		case <-ticker.C():
			ticker.Stop()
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
