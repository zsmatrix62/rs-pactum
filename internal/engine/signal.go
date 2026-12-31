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

// SendSignal processes a signal synchronously under the account lock (validation -> accept -> submit).
func (e *Engine) SendSignal(ctx context.Context, callerID contract.CallerID, contractID contract.ContractID, input contract.SignalInput) (store.SignalRow, error) {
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
		if !inSession {
			return rejectPlan(contract.ReasonNonTradingTime, ""), nil
		}
		if c.Spec.Type.IsRepeat() && (facts.Inflight > 0 || facts.QueueLen > 0) {
			if c.Spec.Params.InflightPolicy == contract.InflightQueue {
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
			go e.DequeueOnce(context.Background(), callerID, contractID)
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
		eval, err := e.evaluateSignal(ctx, b, c0.Spec, input.Kind, now, tradeDate)
		if err != nil {
			closureErr = err
			return err
		}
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
			if c.Spec.Type.IsRepeat() && (facts.Inflight > 0 || facts.QueueLen > 0) {
				if c.Spec.Params.InflightPolicy == contract.InflightQueue {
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
				return rejectPlan(eval.RejectCode, eval.RejectReason), nil
			}
			if eval.Order == nil {
				return rejectPlan(contract.ReasonBrokerUnavailable, "validation result missing"), nil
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
		if closureErr != nil {
			return store.SignalRow{}, closureErr
		}
		reason := contract.ReasonBrokerUnavailable
		var off *account.AccountOfflineError
		var login *account.LoginFailedError
		if errors.As(withErr, &off) || errors.As(withErr, &login) {
			reason = contract.ReasonAccountOffline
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

func (e *Engine) evaluateSignal(ctx context.Context, b broker.Broker, spec contract.Spec, kind contract.SignalKind, now time.Time, tradeDate string) (signalEvalResult, error) {
	side := contract.Direction(kind)
	quote, qerr := e.quotes.Quote(ctx, string(spec.Symbol))
	info, ierr := e.quotes.SecurityInfo(ctx, string(spec.Symbol))
	if qerr != nil || ierr != nil {
		return signalEvalResult{RejectCode: contract.ReasonQuoteUnavailable, RejectReason: "quote unavailable"}, nil
	}
	if quote.TradeDate != tradeDate {
		return signalEvalResult{RejectCode: contract.ReasonQuoteUnavailable, RejectReason: "quote is not for current trade date"}, nil
	}
	orders, oerr := b.Orders(ctx, broker.OrderQuery{Symbol: broker.Symbol(spec.Symbol), OpenOnly: true})
	if oerr != nil || !orders.Complete {
		return signalEvalResult{RejectCode: contract.ReasonBrokerUnavailable, RejectReason: "broker orders query failed or incomplete"}, nil
	}
	for _, ro := range orders.Items {
		if string(ro.Symbol) == string(spec.Symbol) && string(ro.Side) == string(side) && !brokerOrderTerminal(ro.Status) {
			return signalEvalResult{RejectCode: contract.ReasonOrderConflict, RejectReason: "conflicting open order exists"}, nil
		}
	}
	snap, serr := b.Snapshot(ctx)
	if serr != nil {
		return signalEvalResult{RejectCode: contract.ReasonBrokerUnavailable, RejectReason: "broker snapshot failed"}, nil
	}
	var sellable int64
	for _, pos := range snap.Positions {
		if string(pos.Symbol) == string(spec.Symbol) {
			if pos.SellableQty > 0 {
				sellable += int64(pos.SellableQty)
			}
		}
	}
	caps := b.Capabilities()
	plan, rej := pricing.Plan(pricing.PlanInput{
		Side: side, Quantity: spec.Quantity, Price: spec.Price,
		Meta:   pricing.SecurityMeta{Board: pricing.Board(info.Board), TickCents: contract.PriceCents(info.TickCents), IsST: info.IsST, PreCloseCents: contract.PriceCents(info.PreCloseCents)},
		Quote:  pricing.Quote{Last: contract.PriceCents(quote.Last), Ask1: contract.PriceCents(quote.Ask1), Bid1: contract.PriceCents(quote.Bid1), Suspended: quote.Suspended},
		Limits: pricing.AccountLimits{CashCents: contract.MoneyCents(snap.CashCents), Sellable: contract.Shares(sellable), OddLotSellAllowed: caps.OddLotSellAllowed},
	})
	if rej != nil {
		return signalEvalResult{RejectCode: rej.Code, RejectReason: rej.Detail}, nil
	}
	orderID, err := NewID("ord")
	if err != nil {
		return signalEvalResult{}, err
	}
	auditRaw, err := json.Marshal(struct {
		Symbol     contract.Symbol     `json:"symbol"`
		Side       contract.Direction  `json:"side"`
		QuoteLast  int64               `json:"quote_last"`
		Ask1       int64               `json:"ask1"`
		Bid1       int64               `json:"bid1"`
		LimitUp    contract.PriceCents `json:"limit_up"`
		LimitDown  contract.PriceCents `json:"limit_down"`
		LimitPrice contract.PriceCents `json:"limit_price"`
		Qty        contract.Shares     `json:"qty"`
		CashCents  int64               `json:"cash_cents"`
		Sellable   int64               `json:"sellable"`
	}{spec.Symbol, side, quote.Last, quote.Ask1, quote.Bid1, plan.LimitUp, plan.LimitDown, plan.LimitPrice, plan.Qty, snap.CashCents, sellable})
	if err != nil {
		return signalEvalResult{}, err
	}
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
	changed, err := e.st.StartSubmit(ctx, o.OrderID, now)
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}
	submitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), e.cfg.SubmitTimeout.D())
	defer cancel()
	side := broker.SideBuy
	if c.Spec.Type.Directions()[0] == contract.DirectionSell {
		side = broker.SideSell
	}
	req := broker.OrderRequest{Symbol: broker.Symbol(c.Spec.Symbol), Side: side, Qty: broker.Qty(o.Qty), PriceCents: broker.PriceCents(o.LimitPriceCents), TradeDate: o.TradeDate}
	result, err := b.Submit(submitCtx, req)
	// SessionExpired on submit is explicitly known as not accepted: relogin once and resend once.
	var firstBE *broker.BrokerError
	if errors.As(err, &firstBE) && firstBE.Kind == broker.ErrSessionExpired && !firstBE.MaybeSent {
		if nb, rerr := e.acct.ReauthenticateInCallback(ctx, c.Spec.AccountKey); rerr == nil && nb != nil {
			result, err = nb.Submit(submitCtx, req)
		}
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
	return e.st.FinishSubmit(ctx, obs)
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
	now := e.clk.Now().UTC()
	tradeDate := market.BeijingDate(now)
	c0, err := e.st.GetContract(ctx, callerID, contractID)
	if err != nil {
		return
	}
	if c0.Status != contract.ContractActive {
		return
	}
	head, err := e.st.PeekQueued(ctx, contractID)
	if errors.Is(err, store.ErrNotFound) {
		return
	}
	if err != nil {
		return
	}
	if head.ExpiresAt != nil && !now.Before(*head.ExpiresAt) {
		_, _ = e.st.Dequeue(ctx, callerID, contractID, now, tradeDate, func(facts contract.SignalFacts, h store.SignalRow) (contract.SignalPlan, error) {
			return contract.SignalPlan{Action: contract.SignalActionDrop, ReasonCode: contract.ReasonContractNotActive, Reason: "signal expired"}, nil
		})
		return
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
	_ = e.acct.WithBroker(ctx, c0.Spec.AccountKey, func(b broker.Broker) error {
		eval, err := e.evaluateSignal(ctx, b, c0.Spec, head.Kind, now, tradeDate)
		if err != nil {
			return err
		}
		decider := func(facts contract.SignalFacts, h store.SignalRow) (contract.SignalPlan, error) {
			c := facts.Contract
			if h.ExpiresAt != nil && !facts.Now.Before(*h.ExpiresAt) {
				return contract.SignalPlan{Action: contract.SignalActionDrop, Reason: "expired"}, nil
			}
			if c.Status != contract.ContractActive {
				return contract.SignalPlan{Action: contract.SignalActionKeep}, nil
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
					return rejectPlan(eval.RejectCode, eval.RejectReason), nil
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
		if res.Action == contract.SignalActionAccept && res.Plan.Order != nil {
			if err := e.submitOrderLocked(ctx, b, c0, res.Plan.Order, now); err != nil {
				e.log.Error("dequeue submit result error", "error", err, "order_id", res.Plan.Order.OrderID)
			}
		}
		return nil
	})
}
