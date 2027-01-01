package engine

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/account"
	"github.com/zsmatrix62/rs-pactum/internal/broker"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/market"
	"github.com/zsmatrix62/rs-pactum/internal/pricing"
	"github.com/zsmatrix62/rs-pactum/internal/store"
)

func rejectPlan(code contract.ReasonCode, reason string) contract.SignalPlan {
	if reason == "" {
		reason = code.Message()
	}
	return contract.SignalPlan{Action: contract.SignalActionReject, ReasonCode: code, Reason: reason}
}

func (e *Engine) rejectSignal(ctx context.Context, callerID contract.CallerID, contractID contract.ContractID, input contract.SignalInput, code contract.ReasonCode, reason string, now time.Time, tradeDate string) (store.SignalRow, error) {
	receipt, _, err := e.st.AcceptSignal(ctx, callerID, contractID, input, now, tradeDate, func(facts contract.SignalFacts) (contract.SignalPlan, error) {
		return rejectPlan(code, reason), nil
	})
	return receipt, err
}

// signalOperationalReason classifies broker/account failures that must still
// produce a HTTP 200 signal receipt (rejected) instead of an API error.
func signalOperationalReason(err error) (contract.ReasonCode, bool) {
	if err == nil {
		return "", false
	}
	var off *account.AccountOfflineError
	var login *account.LoginFailedError
	if errors.As(err, &off) || errors.As(err, &login) {
		return contract.ReasonAccountOffline, true
	}
	var unavail *account.BrokerUnavailableError
	var rate *account.RateLimitError
	var be *broker.BrokerError
	if errors.As(err, &unavail) || errors.As(err, &rate) || errors.As(err, &be) {
		return contract.ReasonBrokerUnavailable, true
	}
	return "", false
}

// SendSignal processes a signal synchronously under the account lock (validation -> accept -> submit).
func (e *Engine) SendSignal(ctx context.Context, callerID contract.CallerID, contractID contract.ContractID, input contract.SignalInput) (store.SignalRow, error) {
	ctx = e.withHooks(ctx)
	now := e.clk.Now().UTC()
	tradeDate := market.BeijingDate(now)
	c0, err := e.st.GetContract(ctx, callerID, contractID)
	if err != nil {
		return store.SignalRow{}, err
	}
	if input.CallerID == "" {
		input.CallerID = callerID
	}
	if input.ContractID == "" {
		input.ContractID = contractID
	}
	if input.ExpiresAt != nil && input.ExpiresAt.After(c0.Spec.ValidUntil) {
		return store.SignalRow{}, contract.FieldErrorf("expires_at", "must not be later than contract valid_until")
	}
	if existing, err := e.st.GetSignalByCallerID(ctx, callerID, input.SignalID); err == nil {
		return existing, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return store.SignalRow{}, err
	}
	calOK, err := e.calendarAvailable(ctx, now)
	if err != nil {
		return store.SignalRow{}, err
	}
	tradingDay, err := e.st.IsTradingDay(ctx, market.DateOnly(now))
	if err != nil {
		return store.SignalRow{}, err
	}
	inSession := market.IsTradingSession(now)
	basicDecider := func(facts contract.SignalFacts) (contract.SignalPlan, error) {
		c := facts.Contract
		if c.Status != contract.ContractActive {
			return rejectPlan(contract.ReasonContractNotActive, ""), nil
		}
		if !directionMatches(c.Spec.Type, input.Kind) {
			return rejectPlan(contract.ReasonDirectionMismatch, ""), nil
		}
		if !facts.Now.Before(c.Spec.ValidUntil) {
			return rejectPlan(contract.ReasonContractNotActive, "contract expired"), nil
		}
		if exhausted, code := c.QuotaExhausted(facts.Accepted, facts.Daily); exhausted {
			return rejectPlan(code, ""), nil
		}
		if c.ReachedMaxDays(facts.ExecutedDays, facts.TradeDate, c.LastExecTradeDate) {
			return rejectPlan(contract.ReasonContractNotActive, "contract max_days reached"), nil
		}
		if !e.isSupportedSymbol(c.Spec.Symbol) {
			return rejectPlan(contract.ReasonUnsupportedSymbol, ""), nil
		}
		if !calOK {
			return rejectPlan(contract.ReasonCalendarUnavailable, ""), nil
		}
		if !tradingDay || !inSession {
			return rejectPlan(contract.ReasonNonTradingTime, ""), nil
		}
		if c.Spec.Type.IsRepeat() && (facts.Inflight > 0 || facts.QueueLen > 0) {
			if c.Spec.Params.InflightPolicy == contract.InflightQueue {
				if input.ExpiresAt != nil && !facts.Now.Before(*input.ExpiresAt) {
					return rejectPlan(contract.ReasonContractNotActive, "signal expired"), nil
				}
				exp := input.ExpiresAt
				if exp == nil {
					v := c.Spec.ValidUntil.UTC()
					exp = &v
				}
				return contract.SignalPlan{Action: contract.SignalActionQueue, QueueExpiresAt: exp}, nil
			}
			return rejectPlan(contract.ReasonInflightExists, ""), nil
		}
		return contract.SignalPlan{Action: contract.SignalActionKeep}, nil
	}
	receipt, plan, err := e.st.AcceptSignal(ctx, callerID, contractID, input, now, tradeDate, basicDecider)
	if err != nil {
		return store.SignalRow{}, err
	}
	if plan.Action == contract.SignalActionQueue {
		if receipt.Result == contract.SignalQueued {
			e.safeGo("dequeue_trigger", func() { e.DequeueOnce(e.rootContext(), callerID, contractID) })
		}
		return receipt, nil
	}
	if plan.Action == contract.SignalActionReject {
		return receipt, nil
	}
	// plan.Action == Keep: perform external validation and final acceptance/submission under account lock.
	var finalReceipt store.SignalRow
	var closureErr error
	withErr := e.acct.WithBroker(ctx, c0.Spec.AccountKey, func(b broker.Broker) error {
		if e.rootCtx != nil && !e.isRecovered(c0.Spec.AccountKey) {
			return &account.AccountOfflineError{Reason: broker.OfflineNetwork}
		}
		closureErr = nil
		now = e.clk.Now().UTC()
		tradeDate = market.BeijingDate(now)
		calOK, err = e.calendarAvailable(ctx, now)
		if err != nil {
			closureErr = err
			return err
		}
		tradingDay, err = e.st.IsTradingDay(ctx, market.DateOnly(now))
		if err != nil {
			closureErr = err
			return err
		}
		inSession = market.IsTradingSession(now)
		eval, err := e.evaluateSignal(ctx, b, c0.Spec, input.Kind, now, tradeDate)
		if err != nil {
			closureErr = err
			return err
		}
		// Refresh time again right before the final acceptance transaction.
		now = e.clk.Now().UTC()
		tradeDate = market.BeijingDate(now)
		calOK, err = e.calendarAvailable(ctx, now)
		if err != nil {
			closureErr = err
			return err
		}
		tradingDay, err = e.st.IsTradingDay(ctx, market.DateOnly(now))
		if err != nil {
			closureErr = err
			return err
		}
		inSession = market.IsTradingSession(now)
		finalDecider := func(facts contract.SignalFacts) (contract.SignalPlan, error) {
			c := facts.Contract
			if c.Status != contract.ContractActive {
				return rejectPlan(contract.ReasonContractNotActive, ""), nil
			}
			if !directionMatches(c.Spec.Type, input.Kind) {
				return rejectPlan(contract.ReasonDirectionMismatch, ""), nil
			}
			if !facts.Now.Before(c.Spec.ValidUntil) {
				return rejectPlan(contract.ReasonContractNotActive, "contract expired"), nil
			}
			if exhausted, code := c.QuotaExhausted(facts.Accepted, facts.Daily); exhausted {
				return rejectPlan(code, ""), nil
			}
			if c.ReachedMaxDays(facts.ExecutedDays, facts.TradeDate, c.LastExecTradeDate) {
				return rejectPlan(contract.ReasonContractNotActive, "contract max_days reached"), nil
			}
			if !e.isSupportedSymbol(c.Spec.Symbol) {
				return rejectPlan(contract.ReasonUnsupportedSymbol, ""), nil
			}
			if !calOK {
				return rejectPlan(contract.ReasonCalendarUnavailable, ""), nil
			}
			if !tradingDay || !inSession || !market.IsTradingSession(facts.Now) {
				return rejectPlan(contract.ReasonNonTradingTime, ""), nil
			}
			if c.Spec.Type.IsRepeat() && (facts.Inflight > 0 || facts.QueueLen > 0) {
				if c.Spec.Params.InflightPolicy == contract.InflightQueue {
					if input.ExpiresAt != nil && !facts.Now.Before(*input.ExpiresAt) {
						return rejectPlan(contract.ReasonContractNotActive, "signal expired"), nil
					}
					exp := input.ExpiresAt
					if exp == nil {
						v := c.Spec.ValidUntil.UTC()
						exp = &v
					}
					return contract.SignalPlan{Action: contract.SignalActionQueue, QueueExpiresAt: exp}, nil
				}
				return rejectPlan(contract.ReasonInflightExists, ""), nil
			}
			if eval.RejectCode != "" {
				plan := rejectPlan(eval.RejectCode, eval.RejectReason)
				plan.AuditPayload = eval.AuditPayload
				return plan, nil
			}
			if eval.Order == nil {
				return rejectPlan(contract.ReasonBrokerUnavailable, "validation result missing"), nil
			}
			if eval.Order.TradeDate != facts.TradeDate {
				return rejectPlan(contract.ReasonQuoteUnavailable, "quote is not for current trade date"), nil
			}
			return contract.SignalPlan{Action: contract.SignalActionAccept, Order: eval.Order, AuditPayload: eval.AuditPayload}, nil
		}
		r, p, err := e.st.AcceptSignal(ctx, callerID, contractID, input, now, tradeDate, finalDecider)
		if err != nil {
			return err
		}
		finalReceipt = r
		if p.Action == contract.SignalActionAccept && p.Order != nil {
			if err := e.submitOrderLocked(ctx, b, c0, p.Order, now); err != nil {
				e.log.Error("submit order result error", "error", err, "order_id", p.Order.OrderID)
			}
		}
		return nil
	})
	if withErr != nil {
		reason, operational := signalOperationalReason(withErr)
		if !operational {
			reason, operational = signalOperationalReason(closureErr)
		}
		if !operational {
			if closureErr != nil {
				return store.SignalRow{}, closureErr
			}
			return store.SignalRow{}, withErr
		}
		receipt, err := e.rejectSignal(ctx, callerID, contractID, input, reason, "", now, tradeDate)
		if err != nil {
			return store.SignalRow{}, err
		}
		return receipt, nil
	}
	if finalReceipt.Result == "" {
		// likely duplicate/keep edge: re-read by signal id
		if existing, err := e.st.GetSignalByCallerID(ctx, callerID, input.SignalID); err == nil {
			return existing, nil
		}
	}
	return finalReceipt, nil
}

type signalEvalResult struct {
	Order        *contract.OrderDraft
	RejectCode   contract.ReasonCode
	RejectReason string
	AuditPayload json.RawMessage
}

type signalAuditSnapshot struct {
	Symbol     contract.Symbol     `json:"symbol"`
	Side       contract.Direction  `json:"side"`
	QuoteLast  int64               `json:"quote_last,omitempty"`
	Ask1       int64               `json:"ask1,omitempty"`
	Bid1       int64               `json:"bid1,omitempty"`
	QuoteDate  string              `json:"quote_trade_date,omitempty"`
	ObservedAt string              `json:"observed_at,omitempty"`
	LimitUp    contract.PriceCents `json:"limit_up,omitempty"`
	LimitDown  contract.PriceCents `json:"limit_down,omitempty"`
	LimitPrice contract.PriceCents `json:"limit_price,omitempty"`
	Qty        contract.Shares     `json:"qty,omitempty"`
	CashCents  int64               `json:"cash_cents,omitempty"`
	Sellable   int64               `json:"sellable,omitempty"`
	ReasonCode contract.ReasonCode `json:"reason_code,omitempty"`
	Reason     string              `json:"reason,omitempty"`
}

func marshalSignalAudit(a signalAuditSnapshot) json.RawMessage {
	b, err := json.Marshal(a)
	if err != nil {
		return nil
	}
	return b
}

func (e *Engine) evaluateSignal(ctx context.Context, b broker.Broker, spec contract.Spec, kind contract.SignalKind, now time.Time, tradeDate string) (signalEvalResult, error) {
	side := contract.Direction(kind)
	audit := signalAuditSnapshot{Symbol: spec.Symbol, Side: side}
	reject := func(code contract.ReasonCode, reason string) signalEvalResult {
		audit.ReasonCode = code
		audit.Reason = reason
		return signalEvalResult{RejectCode: code, RejectReason: reason, AuditPayload: marshalSignalAudit(audit)}
	}
	quote, qerr := e.quotes.Quote(ctx, string(spec.Symbol))
	info, ierr := e.quotes.SecurityInfo(ctx, string(spec.Symbol))
	if qerr != nil || ierr != nil {
		return reject(contract.ReasonQuoteUnavailable, "quote unavailable"), nil
	}
	audit.QuoteLast = quote.Last
	audit.Ask1 = quote.Ask1
	audit.Bid1 = quote.Bid1
	audit.QuoteDate = quote.TradeDate
	if !quote.ObservedAt.IsZero() {
		audit.ObservedAt = quote.ObservedAt.UTC().Format(time.RFC3339)
	}
	if quote.TradeDate != tradeDate {
		return reject(contract.ReasonQuoteUnavailable, "quote is not for current trade date"), nil
	}
	orders, oerr := b.Orders(ctx, broker.OrderQuery{Symbol: broker.Symbol(spec.Symbol), OpenOnly: true})
	if oerr != nil {
		return signalEvalResult{}, oerr
	}
	if !orders.Complete {
		return reject(contract.ReasonBrokerUnavailable, "broker orders query failed or incomplete"), nil
	}
	for _, ro := range orders.Items {
		if string(ro.Symbol) == string(spec.Symbol) && string(ro.Side) == string(side) && !brokerOrderTerminal(ro.Status) {
			return reject(contract.ReasonOrderConflict, "conflicting open order exists"), nil
		}
	}
	snap, serr := b.Snapshot(ctx)
	if serr != nil {
		return signalEvalResult{}, serr
	}
	audit.CashCents = snap.CashCents
	var sellable int64
	for _, pos := range snap.Positions {
		if string(pos.Symbol) == string(spec.Symbol) {
			if pos.SellableQty > 0 {
				sellable += int64(pos.SellableQty)
			}
		}
	}
	audit.Sellable = sellable
	caps := b.Capabilities()
	plan, rej := pricing.Plan(pricing.PlanInput{
		Side: side, Quantity: spec.Quantity, Price: spec.Price,
		Meta:   pricing.SecurityMeta{Board: pricing.Board(info.Board), TickCents: contract.PriceCents(info.TickCents), IsST: info.IsST, PreCloseCents: contract.PriceCents(info.PreCloseCents)},
		Quote:  pricing.Quote{Last: contract.PriceCents(quote.Last), Ask1: contract.PriceCents(quote.Ask1), Bid1: contract.PriceCents(quote.Bid1), Suspended: quote.Suspended},
		Limits: pricing.AccountLimits{CashCents: contract.MoneyCents(snap.CashCents), Sellable: contract.Shares(sellable), OddLotSellAllowed: caps.OddLotSellAllowed},
	})
	if rej != nil {
		return reject(rej.Code, rej.Detail), nil
	}
	audit.LimitUp = plan.LimitUp
	audit.LimitDown = plan.LimitDown
	audit.LimitPrice = plan.LimitPrice
	audit.Qty = plan.Qty
	orderID, err := NewID("ord")
	if err != nil {
		return signalEvalResult{}, err
	}
	auditRaw := marshalSignalAudit(audit)
	paramsJSON, err := json.Marshal(struct {
		OrderID         contract.OrderID    `json:"order_id"`
		PriceMode       contract.PriceMode  `json:"price_mode"`
		LimitPriceCents contract.PriceCents `json:"limit_price_cents"`
		ReferencePrice  contract.PriceCents `json:"reference_price_cents,omitempty"`
		LimitUp         contract.PriceCents `json:"limit_up_cents"`
		LimitDown       contract.PriceCents `json:"limit_down_cents"`
		EstAmountCents  contract.MoneyCents `json:"est_amount_cents"`
	}{contract.OrderID(orderID), spec.Price.Mode, contract.PriceCents(plan.LimitPrice), contract.PriceCents(plan.ReferencePrice), contract.PriceCents(plan.LimitUp), contract.PriceCents(plan.LimitDown), contract.MoneyCents(plan.EstAmountCents)})
	if err != nil {
		return signalEvalResult{}, err
	}
	return signalEvalResult{
		Order:        &contract.OrderDraft{OrderID: contract.OrderID(orderID), Qty: plan.Qty, LimitPriceCents: contract.PriceCents(plan.LimitPrice), PriceMode: spec.Price.Mode, TradeDate: tradeDate, ParamsJSON: paramsJSON},
		AuditPayload: auditRaw,
	}, nil
}

func brokerOrderTerminal(s broker.OrderStatus) bool {
	return s == broker.StatusFilled || s == broker.StatusCanceled || s == broker.StatusRejected
}

// submitOrderLocked performs StartSubmit -> broker.Submit (independent ctx) -> FinishSubmit.
func (e *Engine) submitOrderLocked(ctx context.Context, b broker.Broker, c contract.Contract, o *contract.OrderDraft, now time.Time) error {
	dbCtx, dbCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	changed, err := e.st.StartSubmit(dbCtx, o.OrderID, now)
	dbCancel()
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}
	e.callHook(func(h *hooks) func() { return h.AfterSubmitStartedBeforeBrokerCall })
	submitCtx, submitCancel := context.WithTimeout(e.rootContext(), e.cfg.SubmitTimeout.D())
	defer submitCancel()
	side := broker.SideBuy
	if c.Spec.Type.Directions()[0] == contract.DirectionSell {
		side = broker.SideSell
	}
	req := broker.OrderRequest{Symbol: broker.Symbol(c.Spec.Symbol), Side: side, Qty: broker.Qty(o.Qty), PriceCents: broker.PriceCents(o.LimitPriceCents), TradeDate: o.TradeDate}
	result, err := b.Submit(submitCtx, req)
	// SessionExpired on submit is explicitly known as not accepted: relogin once and resend once.
	var firstBE *broker.BrokerError
	if errors.As(err, &firstBE) && firstBE.Kind == broker.ErrSessionExpired && !firstBE.MaybeSent {
		nb, rerr := e.acct.ReauthenticateInCallback(ctx, c.Spec.AccountKey)
		if rerr != nil || nb == nil {
			// The broker explicitly confirmed the order was not accepted; release it back
			// to the unsent-pending path instead of terminalizing as rejected.
			rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			_ = e.st.ResetUnsentSubmit(rctx, o.OrderID, e.clk.Now().UTC())
			rcancel()
			if rerr != nil {
				return rerr
			}
			return errors.New("re-authentication returned no broker session")
		}
		result, err = nb.Submit(submitCtx, req)
	}
	if err == nil && result.Outcome == broker.SubmitAccepted {
		e.callHook(func(h *hooks) func() { return h.AfterBrokerAcceptBeforeResultCommit })
	}
	obs := store.SubmitObservation{OrderID: o.OrderID, Now: e.clk.Now().UTC()}
	if err != nil {
		var be *broker.BrokerError
		if errors.As(err, &be) {
			if be.MaybeSent {
				obs.Status = contract.OrderUnknown
				obs.EventType = contract.EventOrderUnknown
				obs.AuditPayload = auditJSON(struct {
					Outcome   string `json:"outcome"`
					ErrorKind string `json:"error_kind"`
					MaybeSent bool   `json:"maybe_sent"`
					OrderID   string `json:"order_id"`
				}{"error", string(be.Kind), true, string(o.OrderID)})
			} else {
				obs.Status = contract.OrderRejected
				obs.EventType = contract.EventOrderRejected
				reason := string(be.Kind)
				obs.RejectReason = &reason
				obs.AuditPayload = auditJSON(struct {
					Outcome   string `json:"outcome"`
					ErrorKind string `json:"error_kind"`
					MaybeSent bool   `json:"maybe_sent"`
					OrderID   string `json:"order_id"`
				}{"error", string(be.Kind), false, string(o.OrderID)})
			}
		} else {
			obs.Status = contract.OrderUnknown
			obs.EventType = contract.EventOrderUnknown
			obs.AuditPayload = auditJSON(struct {
				Outcome string `json:"outcome"`
				Error   string `json:"error"`
				OrderID string `json:"order_id"`
			}{"unknown", "unexpected", string(o.OrderID)})
		}
	} else {
		switch result.Outcome {
		case broker.SubmitAccepted:
			obs.Status = contract.OrderSubmitted
			obs.EventType = contract.EventOrderSubmitted
			t := obs.Now
			obs.SubmittedAt = &t
			refID := result.Ref.ID
			short := result.Ref.ShortID
			date := result.Ref.Date
			if refID == "" && short == "" {
				obs.Status = contract.OrderUnknown
				obs.EventType = contract.EventOrderUnknown
				break
			}
			if refID != "" {
				obs.BrokerOrderID = &refID
				if short == "" {
					if idx := indexByte(refID, '_'); idx > 0 && idx+1 < len(refID) {
						short = refID[idx+1:]
					}
				}
			}
			if short != "" {
				obs.BrokerOrderNo = &short
				if date == "" {
					date = o.TradeDate
				}
			}
			if date != "" {
				normalized := normalizeDate(date)
				if normalized != "" {
					obs.BrokerOrderDate = &normalized
				}
			}
			obs.AuditPayload = auditJSON(struct {
				Outcome       string `json:"outcome"`
				BrokerOrderID string `json:"broker_order_id,omitempty"`
				BrokerOrderNo string `json:"broker_order_no,omitempty"`
				OrderID       string `json:"order_id"`
			}{"accepted", refID, short, string(o.OrderID)})
		case broker.SubmitRejected:
			obs.Status = contract.OrderRejected
			obs.EventType = contract.EventOrderRejected
			reason := result.RejectReason
			obs.RejectReason = &reason
			obs.AuditPayload = auditJSON(struct {
				Outcome      string `json:"outcome"`
				RejectReason string `json:"reject_reason"`
				OrderID      string `json:"order_id"`
			}{"rejected", reason, string(o.OrderID)})
		default:
			obs.Status = contract.OrderUnknown
			obs.EventType = contract.EventOrderUnknown
		}
	}
	finishCtx, finishCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer finishCancel()
	if err := e.st.FinishSubmit(finishCtx, obs); err != nil {
		return err
	}
	e.callHook(func(h *hooks) func() { return h.AfterSubmitResultCommitBeforeResponse })
	return nil
}

func auditJSON[T any](v T) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func indexByte(s string, b byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == b {
			return i
		}
	}
	return -1
}

func normalizeDate(s string) string {
	if len(s) == 8 {
		return s[0:4] + "-" + s[4:6] + "-" + s[6:8]
	}
	if len(s) >= 10 {
		return s[:10]
	}
	return ""
}

// DequeueOnce attempts to process the queue head for a contract (called on triggers/scan).
func (e *Engine) DequeueOnce(ctx context.Context, callerID contract.CallerID, contractID contract.ContractID) {
	e.dequeueOnce(ctx, callerID, contractID, false)
}

func (e *Engine) dequeueOnce(ctx context.Context, callerID contract.CallerID, contractID contract.ContractID, allowUnrecovered bool) {
	ctx = e.withHooks(ctx)
	now := e.clk.Now().UTC()
	tradeDate := market.BeijingDate(now)
	c0, err := e.st.GetContract(ctx, callerID, contractID)
	if err != nil {
		return
	}
	if c0.Status != contract.ContractActive {
		return
	}
	if !allowUnrecovered && e.rootCtx != nil && !e.isRecovered(c0.Spec.AccountKey) {
		return
	}
	tradingDay, tdErr := e.st.IsTradingDay(ctx, market.DateOnly(now))
	if tdErr != nil || !tradingDay {
		return
	}
	const maxDequeueSteps = 100
	head, err := e.st.PeekQueued(ctx, contractID)
	if errors.Is(err, store.ErrNotFound) {
		return
	}
	if err != nil {
		return
	}
	if head.ExpiresAt != nil && !now.Before(*head.ExpiresAt) {
		for i := 0; i < maxDequeueSteps; i++ {
			res, derr := e.st.Dequeue(ctx, callerID, contractID, now, tradeDate, func(facts contract.SignalFacts, h store.SignalRow) (contract.SignalPlan, error) {
				if h.ExpiresAt != nil && !facts.Now.Before(*h.ExpiresAt) {
					return contract.SignalPlan{Action: contract.SignalActionDrop, ReasonCode: contract.ReasonContractNotActive, Reason: "signal expired"}, nil
				}
				return contract.SignalPlan{Action: contract.SignalActionKeep}, nil
			})
			if derr != nil {
				return
			}
			if res.Action == contract.SignalActionDrop || res.Action == contract.SignalActionReject {
				continue
			}
			break
		}
		head, err = e.st.PeekQueued(ctx, contractID)
		if err != nil {
			return
		}
		if head.ExpiresAt != nil && !now.Before(*head.ExpiresAt) {
			return
		}
	}
	// Do not call the broker when the contract already has an inflight or unknown order.
	if _, _, inflight, unknown, _, err := e.st.ContractCounts(ctx, contractID, tradeDate); err == nil && (inflight > 0 || unknown > 0) {
		return
	}
	if !market.IsTradingSession(now) {
		return
	}
	if ok, err := e.calendarAvailable(ctx, now); err != nil || !ok {
		return
	}
	withErr := e.acct.WithBroker(ctx, c0.Spec.AccountKey, func(b broker.Broker) error {
		for step := 0; step < maxDequeueSteps; step++ {
			now = e.clk.Now().UTC()
			tradeDate = market.BeijingDate(now)
			head, err := e.st.PeekQueued(ctx, contractID)
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			if head.ExpiresAt != nil && !now.Before(*head.ExpiresAt) {
				res, derr := e.st.Dequeue(ctx, callerID, contractID, now, tradeDate, func(facts contract.SignalFacts, h store.SignalRow) (contract.SignalPlan, error) {
					if h.ExpiresAt != nil && !facts.Now.Before(*h.ExpiresAt) {
						return contract.SignalPlan{Action: contract.SignalActionDrop, ReasonCode: contract.ReasonContractNotActive, Reason: "signal expired"}, nil
					}
					return contract.SignalPlan{Action: contract.SignalActionKeep}, nil
				})
				if derr != nil {
					return derr
				}
				if res.Action == contract.SignalActionDrop || res.Action == contract.SignalActionReject {
					continue
				}
				return nil
			}
			tradingDay, tdErr = e.st.IsTradingDay(ctx, market.DateOnly(now))
			if tdErr != nil {
				return tdErr
			}
			if !tradingDay {
				return nil
			}
			calOK, calErr := e.calendarAvailable(ctx, now)
			if calErr != nil {
				return calErr
			}
			if !calOK {
				return nil
			}
			if !market.IsTradingSession(now) {
				return nil
			}
			eval, err := e.evaluateSignal(ctx, b, c0.Spec, head.Kind, now, tradeDate)
			if err != nil {
				return err
			}
			// Recompute time right before committing the dequeue decision.
			now = e.clk.Now().UTC()
			tradeDate = market.BeijingDate(now)
			tradingDay, tdErr = e.st.IsTradingDay(ctx, market.DateOnly(now))
			if tdErr != nil {
				return tdErr
			}
			calOK, calErr = e.calendarAvailable(ctx, now)
			if calErr != nil {
				return calErr
			}
			orderTradeDate := tradeDate
			if eval.Order != nil {
				orderTradeDate = eval.Order.TradeDate
			}
			decider := func(facts contract.SignalFacts, h store.SignalRow) (contract.SignalPlan, error) {
				if h.SignalID != head.SignalID || h.Kind != head.Kind {
					return contract.SignalPlan{Action: contract.SignalActionKeep}, nil
				}
				c := facts.Contract
				if h.ExpiresAt != nil && !facts.Now.Before(*h.ExpiresAt) {
					return contract.SignalPlan{Action: contract.SignalActionDrop, ReasonCode: contract.ReasonContractNotActive, Reason: "signal expired"}, nil
				}
				if c.Status.Terminal() {
					return contract.SignalPlan{Action: contract.SignalActionDrop, Reason: "contract ended"}, nil
				}
				if !facts.Now.Before(c.Spec.ValidUntil) {
					return contract.SignalPlan{Action: contract.SignalActionDrop, Reason: "contract expired"}, nil
				}
				if c.ReachedMaxDays(facts.ExecutedDays, facts.TradeDate, c.LastExecTradeDate) {
					return contract.SignalPlan{Action: contract.SignalActionDrop, Reason: "contract max_days reached"}, nil
				}
				if c.Status != contract.ContractActive {
					return contract.SignalPlan{Action: contract.SignalActionKeep}, nil
				}
				if !market.IsTradingSession(facts.Now) {
					return contract.SignalPlan{Action: contract.SignalActionKeep}, nil
				}
				if !tradingDay || !calOK {
					return contract.SignalPlan{Action: contract.SignalActionKeep}, nil
				}
				if orderTradeDate != facts.TradeDate {
					return contract.SignalPlan{Action: contract.SignalActionKeep}, nil
				}
				if !e.isSupportedSymbol(c.Spec.Symbol) {
					return rejectPlan(contract.ReasonUnsupportedSymbol, ""), nil
				}
				if !directionMatches(c.Spec.Type, h.Kind) {
					return rejectPlan(contract.ReasonDirectionMismatch, ""), nil
				}
				if exhausted, code := c.QuotaExhausted(facts.Accepted, facts.Daily); exhausted {
					return rejectPlan(code, ""), nil
				}
				if facts.Inflight > 0 || facts.Unknown > 0 {
					return contract.SignalPlan{Action: contract.SignalActionKeep}, nil
				}
				if eval.RejectCode != "" {
					switch eval.RejectCode {
					case contract.ReasonAccountOffline, contract.ReasonBrokerUnavailable, contract.ReasonQuoteUnavailable, contract.ReasonCalendarUnavailable:
						return contract.SignalPlan{Action: contract.SignalActionKeep}, nil
					default:
						plan := rejectPlan(eval.RejectCode, eval.RejectReason)
						plan.AuditPayload = eval.AuditPayload
						return plan, nil
					}
				}
				if eval.Order == nil {
					return contract.SignalPlan{Action: contract.SignalActionKeep}, nil
				}
				return contract.SignalPlan{Action: contract.SignalActionAccept, Order: eval.Order, AuditPayload: eval.AuditPayload}, nil
			}
			res, err := e.st.Dequeue(ctx, callerID, contractID, now, tradeDate, decider)
			if err != nil {
				return err
			}
			switch res.Action {
			case contract.SignalActionAccept:
				if res.Plan.Order != nil {
					if serr := e.submitOrderLocked(ctx, b, c0, res.Plan.Order, now); serr != nil {
						e.log.Error("dequeue submit result error", "error", serr, "order_id", res.Plan.Order.OrderID)
					}
				}
				return nil
			case contract.SignalActionReject, contract.SignalActionDrop:
				continue
			default:
				return nil
			}
		}
		return nil
	})
	if withErr != nil {
		e.log.Warn("dequeue failed", "contract_id", contractID, "error", withErr)
	}
}
