package engine_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/account"
	"github.com/zsmatrix62/rs-pactum/internal/broker"
	brokerfake "github.com/zsmatrix62/rs-pactum/internal/broker/fake"
	"github.com/zsmatrix62/rs-pactum/internal/clock"
	"github.com/zsmatrix62/rs-pactum/internal/config"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/engine"
	"github.com/zsmatrix62/rs-pactum/internal/market"
	marketfake "github.com/zsmatrix62/rs-pactum/internal/market/fake"
	"github.com/zsmatrix62/rs-pactum/internal/store"
	"github.com/zsmatrix62/rs-pactum/internal/testkit"
)

type replayEnv struct {
	st         *store.Store
	bf         *brokerfake.Fake
	mf         *marketfake.Fake
	clk        *clock.Fake
	acct       *account.Service
	eng        *engine.Engine
	cfg        config.EngineConfig
	caller     contract.CallerID
	scenarioID string
	keysDir    string
	accountKey contract.AccountKey
	contracts  map[string]contract.ContractID
	lastSignal store.SignalRow
	engCancel  context.CancelFunc
}

type replayCrashState struct {
	Now   time.Time `json:"now"`
	Calls []string  `json:"calls"`
}

func defaultReplayNow() time.Time {
	return time.Date(2026, 12, 31, 10, 0, 0, 0, market.BeijingLocation())
}

func replayScenarioNow(t *testing.T, sc replayScenario) time.Time {
	if sc.Now == "" {
		return defaultReplayNow()
	}
	now, err := time.Parse(time.RFC3339, sc.Now)
	if err != nil {
		t.Fatalf("invalid scenario now: %v", err)
	}
	return now.In(market.BeijingLocation())
}

func deterministicReplayKey(scenarioID, label string) [32]byte {
	return sha256.Sum256([]byte("pactum-replay:" + scenarioID + ":" + label))
}

func writeReplayKeyFiles(t *testing.T, dir, scenarioID string) {
	t.Helper()
	writeOne := func(name, id, label string) {
		key := deterministicReplayKey(scenarioID, label)
		line := id + "=" + base64.StdEncoding.EncodeToString(key[:]) + "\n"
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeOne("enc.keys", "enc_v1", "enc")
	writeOne("fp.keys", "fp_v1", "fp")
}

func readReplayKeyrings(t *testing.T, dir string) (*account.Keyring, *account.Keyring) {
	t.Helper()
	enc, err := account.ReadKeyFile(filepath.Join(dir, "enc.keys"), "PACTUM_REPLAY_ENC_KEY_", "dev", "enc_v1")
	if err != nil {
		t.Fatalf("load enc keyring: %v", err)
	}
	fp, err := account.ReadKeyFile(filepath.Join(dir, "fp.keys"), "PACTUM_REPLAY_FP_KEY_", "dev", "fp_v1")
	if err != nil {
		t.Fatalf("load fp keyring: %v", err)
	}
	return enc, fp
}

func openReplayStore(t *testing.T, clean bool) *store.Store {
	t.Helper()
	if clean {
		st := testkit.OpenTestStore(t)
		testkit.TruncateAll(t, st)
		return st
	}
	dsn := os.Getenv("PACTUM_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("integration: PACTUM_TEST_MYSQL_DSN not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	st, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open replay store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func buildReplayEnv(t *testing.T, st *store.Store, keysDir, scenarioID string, now time.Time) *replayEnv {
	t.Helper()
	enc, fp := readReplayKeyrings(t, keysDir)
	clk := clock.NewFake(now)
	bf := brokerfake.New(broker.KindEMTL, broker.Capabilities{HasSession: true, OddLotSellAllowed: true, CancelIsAsync: true, OrderReportsComplete: true})
	factory := func(kind contract.BrokerType) (broker.Broker, error) { return bf, nil }
	acct := account.NewService(st, enc, fp, clk, factory, account.Limits{
		LoginFailThreshold: 5, LoginHardLimit: 20, CooldownBase: time.Minute, CooldownMax: 15 * time.Minute,
	})
	mf := marketfake.New()
	base := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, market.BeijingLocation())
	days := make([]time.Time, 0, 40)
	for i := -1; i < 40; i++ {
		days = append(days, base.AddDate(0, 0, i))
	}
	mf.SetCalendar(days, nil)
	off := false
	mf.SetInfo(market.SecurityInfo{Symbol: "600519.SH", Board: market.BoardMain, TickCents: 1, PreCloseCents: 160000})
	mf.SetQuote(market.Quote{Symbol: "600519.SH", TradeDate: market.BeijingDate(now), Last: 165000, Ask1: 165100, Bid1: 164900, Suspended: &off, ObservedAt: now})
	cfg := config.Default().Engine
	eng := engine.New(st, acct, mf, mf, clk, cfg, nil)
	return &replayEnv{
		st: st, bf: bf, mf: mf, clk: clk, acct: acct, eng: eng, cfg: cfg,
		caller: contract.CallerID("clr_replay"), scenarioID: scenarioID, keysDir: keysDir,
		contracts: map[string]contract.ContractID{},
	}
}

func newReplayParentEnv(t *testing.T, scenarioID string, now time.Time) *replayEnv {
	t.Helper()
	st := openReplayStore(t, true)
	dir := t.TempDir()
	writeReplayKeyFiles(t, dir, scenarioID)
	env := buildReplayEnv(t, st, dir, scenarioID, now)
	ctx := context.Background()
	if err := st.CreateCaller(ctx, env.caller, [32]byte{1}, now); err != nil {
		t.Fatalf("create caller: %v", err)
	}
	if err := env.eng.RefreshCalendar(ctx); err != nil {
		t.Fatalf("refresh calendar: %v", err)
	}
	t.Cleanup(func() { env.stopEngine() })
	return env
}

func newReplayChildEnv(t *testing.T, scenarioID string, now time.Time) *replayEnv {
	t.Helper()
	st := openReplayStore(t, false)
	keysDir := os.Getenv("PACTUM_REPLAY_KEYS_DIR")
	if keysDir == "" {
		t.Fatal("missing PACTUM_REPLAY_KEYS_DIR")
	}
	env := buildReplayEnv(t, st, keysDir, scenarioID, now)
	t.Cleanup(func() { env.stopEngine() })
	return env
}

func (e *replayEnv) stopEngine() {
	if e.engCancel != nil {
		e.engCancel()
		e.engCancel = nil
	}
	if e.eng != nil {
		e.eng.Stop()
	}
}

func (e *replayEnv) startEngine(t *testing.T) {
	t.Helper()
	e.stopEngine()
	e.eng = engine.New(e.st, e.acct, e.mf, e.mf, e.clk, e.cfg, nil)
	ctx, cancel := context.WithCancel(context.Background())
	e.engCancel = cancel
	if err := e.eng.Start(ctx); err != nil {
		t.Fatalf("engine start: %v", err)
	}
	accounts, err := e.st.ListStartupAccounts(ctx)
	if err != nil {
		t.Fatalf("list startup accounts: %v", err)
	}
	for _, a := range accounts {
		if !e.eng.WaitRecoveredForTest(a.AccountKey, 3*time.Second) {
			t.Fatalf("account %s did not recover", a.AccountKey)
		}
	}
}

func (e *replayEnv) ensureAccountKey(t *testing.T) contract.AccountKey {
	t.Helper()
	if e.accountKey != "" {
		return e.accountKey
	}
	rows, err := e.st.ListAccountKeys(context.Background(), e.caller)
	if err != nil {
		t.Fatalf("list account keys: %v", err)
	}
	if len(rows) == 0 {
		t.Fatal("no account exists")
	}
	e.accountKey = rows[0].AccountKey
	return e.accountKey
}

func (e *replayEnv) findContract(ctx context.Context, t *testing.T, clientID string) (contract.Contract, bool) {
	t.Helper()
	if clientID == "" {
		clientID = e.primaryClientContractID()
	}
	if id, ok := e.contracts[clientID]; ok {
		c, err := e.st.GetContract(ctx, e.caller, id)
		if err != nil {
			return contract.Contract{}, false
		}
		return c, true
	}
	raw := clientID
	rows, _, err := e.st.ListContracts(ctx, e.caller, store.ContractFilter{ClientContractID: &raw}, "", 10)
	if err != nil {
		t.Fatalf("list contracts: %v", err)
	}
	for _, c := range rows {
		if string(c.Spec.ClientContractID) == clientID {
			e.contracts[clientID] = c.ContractID
			return c, true
		}
	}
	return contract.Contract{}, false
}

func (e *replayEnv) primaryClientContractID() string {
	for id := range e.contracts {
		return id
	}
	return ""
}

func (e *replayEnv) resolveContractID(ctx context.Context, t *testing.T, clientID string) contract.ContractID {
	t.Helper()
	c, ok := e.findContract(ctx, t, clientID)
	if !ok {
		t.Fatalf("contract %q not found", clientID)
	}
	return c.ContractID
}

func (e *replayEnv) executeSteps(ctx context.Context, t *testing.T, steps []replayStep) {
	for i, step := range steps {
		e.executeStep(ctx, t, step, i)
	}
}

func (e *replayEnv) executeStep(ctx context.Context, t *testing.T, step replayStep, index int) {
	t.Helper()
	switch step.Kind {
	case "create_account":
		cred := broker.Credential{Username: "replay_user", Password: "replay_pass"}
		row, _, err := e.acct.CreateOrReopen(ctx, e.caller, contract.BrokerEMTL, step.CreateAccount.ClientAccountID, cred, e.clk.Now().UTC())
		if err != nil {
			t.Fatalf("step %d create_account: %v", index, err)
		}
		e.accountKey = row.AccountKey
	case "create_contract":
		st := step.CreateContract
		accountKey := e.ensureAccountKey(t)
		typ := contract.ContractType(st.Type)
		if typ == "" {
			typ = contract.ContractBuy
		}
		symbol := st.Symbol
		if symbol == "" {
			symbol = "600519.SH"
		}
		qty := st.Quantity
		if qty.Value == 0 {
			qty.Unit, qty.Value = "shares", 100
		}
		price := st.Price
		if price.Mode == "" {
			price.Mode = "limit"
		}
		if price.LimitPriceCents == 0 {
			price.LimitPriceCents = 165000
		}
		validUntil := e.clk.Now().UTC().Add(5 * time.Hour)
		if st.ValidUntil != "" {
			v, err := time.Parse(time.RFC3339, st.ValidUntil)
			if err != nil {
				t.Fatalf("step %d valid_until: %v", index, err)
			}
			validUntil = v.UTC()
		}
		params := contract.Params{
			MaxCount: st.Params.MaxCount, DailyMaxCount: st.Params.DailyMaxCount, MaxDays: st.Params.MaxDays,
			InflightPolicy: contract.InflightPolicy(st.Params.InflightPolicy),
		}
		spec := contract.Spec{
			ClientContractID: contract.ClientContractID(st.ClientContractID), Type: typ, TypeVersion: typ.CurrentVersion(),
			AccountKey: accountKey, Symbol: contract.Symbol(symbol),
			Quantity: contract.Quantity{Unit: contract.QuantityUnit(qty.Unit), Value: qty.Value},
			Price:    contract.Price{Mode: contract.PriceMode(price.Mode), LimitPriceCents: contract.PriceCents(price.LimitPriceCents)},
			Params:   params, ValidUntil: validUntil, CancelAfterSeconds: st.CancelAfterSeconds,
		}
		res, err := e.eng.CreateContract(ctx, e.caller, spec)
		if err != nil {
			t.Fatalf("step %d create_contract: %v", index, err)
		}
		e.contracts[st.ClientContractID] = res.Contract.ContractID
	case "signal":
		st := step.Signal
		contractID := e.resolveContractID(ctx, t, st.ClientContractID)
		c, err := e.st.GetContract(ctx, e.caller, contractID)
		if err != nil {
			t.Fatalf("step %d signal get contract: %v", index, err)
		}
		kind := contract.SignalKind(strings.ToLower(st.SignalKind))
		if kind == "" {
			if c.Spec.Type.Directions()[0] == contract.DirectionSell {
				kind = contract.SignalSell
			} else {
				kind = contract.SignalBuy
			}
		}
		input := contract.SignalInput{SignalID: contract.SignalID(st.SignalID), ContractID: contractID, Kind: kind, OccurredAt: e.clk.Now()}
		if st.ExpiresAt != "" {
			exp, err := time.Parse(time.RFC3339, st.ExpiresAt)
			if err != nil {
				t.Fatalf("step %d expires_at: %v", index, err)
			}
			input.ExpiresAt = &exp
		}
		receipt, err := e.eng.SendSignal(ctx, e.caller, contractID, input)
		if err != nil {
			t.Fatalf("step %d signal: %v", index, err)
		}
		e.lastSignal = receipt
	case "pause", "resume", "terminate":
		st := step.Control
		contractID := e.resolveContractID(ctx, t, st.ClientContractID)
		var err error
		switch st.Action {
		case "pause":
			_, err = e.eng.PauseContract(ctx, e.caller, contractID)
		case "resume":
			_, err = e.eng.ResumeContract(ctx, e.caller, contractID)
		case "terminate":
			_, err = e.eng.TerminateContract(ctx, e.caller, contractID)
		}
		if err != nil {
			t.Fatalf("step %d %s: %v", index, st.Action, err)
		}
	case "advance_clock":
		e.clk.Advance(time.Duration(step.AdvanceClock.Seconds) * time.Second)
		e.eng.ScanOnce(ctx)
		e.eng.PollOrdersOnce(ctx)
		e.eng.PollUnknownOnce(ctx)
		e.eng.ClosingReconcileOnce(ctx)
	case "set_quote":
		st := step.SetQuote
		tradeDate := st.TradeDate
		if tradeDate == "" {
			tradeDate = market.BeijingDate(e.clk.Now())
		}
		q := market.Quote{
			Symbol: st.Symbol, TradeDate: tradeDate, Last: st.LastCents, Ask1: st.Ask1Cents, Bid1: st.Bid1Cents,
			Suspended: st.Suspended, ObservedAt: e.clk.Now(),
		}
		e.mf.SetQuote(q)
	case "broker_script":
		e.applyBrokerScript(t, step.BrokerScript, index)
	case "cancel":
		e.eng.PollOrdersOnce(ctx)
	case "restart":
		e.startEngine(t)
	case "assert":
		e.assertInvariant(ctx, t, step.Assert)
	case "crash":
		t.Fatalf("step %d crash must be handled by replay orchestrator", index)
	default:
		t.Fatalf("step %d unsupported kind %q", index, step.Kind)
	}
}

func brokerErrFromStep(st *replayBrokerScriptStep) error {
	if st.ErrorKind == "" {
		return nil
	}
	kind := parseBrokerErrorKind(st.ErrorKind)
	summary := st.ErrorMessage
	if summary == "" {
		summary = st.ErrorKind
	}
	return &broker.BrokerError{Kind: kind, MaybeSent: st.MaybeSent, RetryAfter: time.Duration(st.RetryAfterSeconds) * time.Second, RawSummary: summary}
}

func parseBrokerErrorKind(s string) broker.ErrorKind {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "transport", "timeout", "network":
		return broker.ErrTransport
	case "decode":
		return broker.ErrDecode
	case "broker_api", "api":
		return broker.ErrBrokerAPI
	case "session_expired":
		return broker.ErrSessionExpired
	case "auth_failed":
		return broker.ErrAuthFailed
	case "captcha_failed":
		return broker.ErrCaptchaFailed
	case "captcha_unavailable", "solver_unavailable":
		return broker.ErrCaptchaUnavailable
	case "invalid_input":
		return broker.ErrInvalidInput
	case "rate_limited":
		return broker.ErrRateLimited
	case "unsupported":
		return broker.ErrUnsupported
	default:
		return broker.ErrOther
	}
}

func parseBrokerSide(s string) broker.Side {
	if strings.EqualFold(s, "sell") || strings.EqualFold(s, "s") {
		return broker.SideSell
	}
	return broker.SideBuy
}

func parseBrokerOrderStatus(s string) broker.OrderStatus {
	switch strings.ToLower(s) {
	case "pending_submit":
		return broker.StatusPendingSubmit
	case "submitted":
		return broker.StatusSubmitted
	case "partially_filled":
		return broker.StatusPartiallyFilled
	case "filled":
		return broker.StatusFilled
	case "canceled":
		return broker.StatusCanceled
	case "rejected":
		return broker.StatusRejected
	case "unknown":
		return broker.StatusUnknown
	default:
		return broker.StatusSubmitted
	}
}

func (e *replayEnv) mapRemoteOrder(t *testing.T, o replayRemoteOrder) broker.RemoteOrder {
	t.Helper()
	orderTime := e.clk.Now()
	if o.OrderTime != "" {
		parsed, err := time.Parse(time.RFC3339, o.OrderTime)
		if err != nil {
			t.Fatalf("invalid order_time: %v", err)
		}
		orderTime = parsed
	}
	ref := broker.OrderRef{ID: o.Ref.ID, ShortID: o.Ref.ShortID, Date: o.Ref.Date, Symbol: broker.Symbol(o.Ref.Symbol)}
	if ref.Symbol == "" {
		ref.Symbol = broker.Symbol(o.Symbol)
	}
	var limit, avg *broker.PriceCents
	if o.LimitPriceCents != nil {
		v := broker.PriceCents(*o.LimitPriceCents)
		limit = &v
	}
	if o.AvgPriceCents != nil {
		v := broker.PriceCents(*o.AvgPriceCents)
		avg = &v
	}
	raw := o.RawStatus
	if raw == "" {
		raw = o.Status
	}
	return broker.RemoteOrder{
		Ref: ref, Symbol: broker.Symbol(o.Symbol), Side: parseBrokerSide(o.Side),
		Qty: broker.Qty(o.Qty), FilledQty: broker.Qty(o.FilledQty),
		LimitPriceCents: limit, AvgPriceCents: avg,
		Status: parseBrokerOrderStatus(o.Status), RawStatus: raw, RejectReason: o.RejectReason, OrderTime: orderTime,
	}
}

func (e *replayEnv) applyBrokerScript(t *testing.T, st *replayBrokerScriptStep, index int) {
	t.Helper()
	bErr := brokerErrFromStep(st)
	switch st.methodName() {
	case "login":
		if bErr != nil {
			e.bf.EnqueueLogin(brokerfake.LoginResp{Err: bErr})
			return
		}
		state := broker.SessionState{Status: broker.SessionOnline}
		if st.Online != nil && !*st.Online {
			state.Status = broker.SessionOffline
		}
		e.bf.EnqueueLogin(brokerfake.LoginResp{State: state})
	case "snapshot":
		snap := broker.AccountSnapshot{CashCents: 0, ObservedAt: e.clk.Now()}
		if st.CashCents != nil {
			snap.CashCents = *st.CashCents
		}
		for _, p := range st.Positions {
			snap.Positions = append(snap.Positions, broker.Position{Symbol: broker.Symbol(p.Symbol), TotalQty: broker.Qty(p.Qty), SellableQty: broker.Qty(p.SellableQty)})
		}
		e.bf.EnqueueSnapshot(brokerfake.SnapshotResp{Snap: snap, Err: bErr})
	case "orders":
		complete := true
		if st.Complete != nil {
			complete = *st.Complete
		}
		list := broker.OrderList{Complete: complete}
		for _, o := range st.Orders {
			list.Items = append(list.Items, e.mapRemoteOrder(t, o))
		}
		e.bf.EnqueueOrders(brokerfake.OrdersResp{List: list, Err: bErr})
	case "trades":
		complete := true
		if st.Complete != nil {
			complete = *st.Complete
		}
		list := broker.TradeList{Complete: complete}
		for _, tr := range st.Trades {
			tradedAt := e.clk.Now()
			if tr.TradedAt != "" {
				v, err := time.Parse(time.RFC3339, tr.TradedAt)
				if err != nil {
					t.Fatalf("step %d invalid traded_at: %v", index, err)
				}
				tradedAt = v
			}
			list.Items = append(list.Items, broker.RemoteFill{
				Ref:     broker.OrderRef{ID: tr.Ref.ID, ShortID: tr.Ref.ShortID, Date: tr.Ref.Date, Symbol: broker.Symbol(tr.Ref.Symbol)},
				TradeID: tr.TradeID, PriceCents: broker.PriceCents(tr.PriceCents), Qty: broker.Qty(tr.Qty), TradedAt: tradedAt,
			})
		}
		e.bf.EnqueueTrades(brokerfake.TradesResp{List: list, Err: bErr})
	case "submit":
		if bErr != nil {
			e.bf.EnqueueSubmit(brokerfake.SubmitResp{Err: bErr})
			return
		}
		outcome := broker.SubmitAccepted
		if strings.EqualFold(st.Outcome, "rejected") {
			outcome = broker.SubmitRejected
		}
		ref := broker.OrderRef{ID: st.Ref.ID, ShortID: st.Ref.ShortID, Date: st.Ref.Date, Symbol: broker.Symbol(st.Ref.Symbol)}
		if outcome == broker.SubmitAccepted && ref.ID == "" {
			ref.ID = "20261231_replay_1"
			if ref.Date == "" {
				ref.Date = market.BeijingDate(e.clk.Now())
			}
		}
		e.bf.EnqueueSubmit(brokerfake.SubmitResp{Result: broker.SubmitResult{Outcome: outcome, Ref: ref, RejectReason: st.RejectReason}})
	case "cancel":
		if bErr != nil {
			e.bf.EnqueueCancel(brokerfake.CancelResp{Err: bErr})
			return
		}
		outcome := broker.CancelSubmitted
		if strings.EqualFold(st.Outcome, "rejected") {
			outcome = broker.CancelRejected
		}
		e.bf.EnqueueCancel(brokerfake.CancelResp{Result: broker.CancelResult{Outcome: outcome, RejectReason: st.RejectReason}})
	default:
		t.Fatalf("step %d unsupported broker_script method %q", index, st.Method)
	}
}

func (e *replayEnv) setCrashHook(t *testing.T, at, statePath string) {
	t.Helper()
	crash := func() {
		state := replayCrashState{Now: e.clk.Now().UTC()}
		for _, c := range e.bf.Calls() {
			state.Calls = append(state.Calls, string(c.Method))
		}
		data, err := json.Marshal(state)
		if err != nil {
			os.Exit(87)
		}
		tmp := statePath + ".tmp"
		if err := os.WriteFile(tmp, data, 0o600); err != nil {
			os.Exit(88)
		}
		if err := os.Rename(tmp, statePath); err != nil {
			os.Exit(89)
		}
		os.Exit(86)
	}
	h := engine.NewTestHooks()
	switch at {
	case "BeforeCreateContractCommit":
		h.BeforeCreateContractCommit = crash
	case "AfterCreateContractCommitBeforeResponse":
		h.AfterCreateContractCommitBeforeResponse = crash
	case "BeforeSignalAcceptCommit":
		h.BeforeSignalAcceptCommit = crash
	case "AfterSignalAcceptCommit":
		h.AfterSignalAcceptCommit = crash
	case "AfterSubmitStartedBeforeBrokerCall":
		h.AfterSubmitStartedBeforeBrokerCall = crash
	case "AfterBrokerAcceptBeforeResultCommit":
		h.AfterBrokerAcceptBeforeResultCommit = crash
	case "AfterSubmitResultCommitBeforeResponse":
		h.AfterSubmitResultCommitBeforeResponse = crash
	case "AfterFillWriteBeforeCommit":
		h.AfterFillWriteBeforeCommit = crash
	case "AfterFillCommit":
		h.AfterFillCommit = crash
	case "BeforeTerminalReleaseCommit":
		h.BeforeTerminalReleaseCommit = crash
	case "AfterTerminalReleaseCommit":
		h.AfterTerminalReleaseCommit = crash
	case "BeforeReclaimCommit":
		h.BeforeReclaimCommit = crash
	default:
		t.Fatalf("unknown crash point %q", at)
	}
	e.eng.SetTestHooks(h)
}

func (e *replayEnv) assertInvariant(ctx context.Context, t *testing.T, st *replayAssertStep) {
	t.Helper()
	countMethod := func(m brokerfake.Method) int { return len(e.bf.CallsOf(m)) }
	switch st.Invariant {
	case "submit_calls_exactly_once":
		if n := countMethod(brokerfake.MethodSubmit); n != 1 {
			t.Fatalf("invariant %s: submit calls = %d, want 1", st.Invariant, n)
		}
	case "submit_calls_at_most_once":
		if n := countMethod(brokerfake.MethodSubmit); n > 1 {
			t.Fatalf("invariant %s: submit calls = %d, want <=1", st.Invariant, n)
		}
	case "submit_calls_zero":
		if n := countMethod(brokerfake.MethodSubmit); n != 0 {
			t.Fatalf("invariant %s: submit calls = %d, want 0", st.Invariant, n)
		}
	case "submit_calls_count":
		if st.Count == nil {
			t.Fatalf("invariant %s requires count", st.Invariant)
		}
		if n := countMethod(brokerfake.MethodSubmit); n != *st.Count {
			t.Fatalf("invariant %s: submit calls = %d, want %d", st.Invariant, n, *st.Count)
		}
	case "cancel_calls_count":
		if st.Count == nil {
			t.Fatalf("invariant %s requires count", st.Invariant)
		}
		if n := countMethod(brokerfake.MethodCancel); n != *st.Count {
			t.Fatalf("invariant %s: cancel calls = %d, want %d", st.Invariant, n, *st.Count)
		}
	case "contract_absent":
		if _, ok := e.findContract(ctx, t, st.ClientContractID); ok {
			t.Fatalf("invariant %s: contract %q exists", st.Invariant, st.ClientContractID)
		}
	case "contract_status":
		c, ok := e.findContract(ctx, t, st.ClientContractID)
		if !ok {
			t.Fatalf("invariant %s: contract %q not found", st.Invariant, st.ClientContractID)
		}
		if string(c.Status) != st.Status {
			t.Fatalf("invariant %s: contract status = %s, want %s", st.Invariant, c.Status, st.Status)
		}
	case "unknown_paused":
		c, ok := e.findContract(ctx, t, st.ClientContractID)
		if !ok {
			t.Fatalf("invariant %s: contract not found", st.Invariant)
		}
		if c.Status != contract.ContractPaused || c.PauseReason() != "unknown" {
			t.Fatalf("invariant %s: contract status=%s pause_reason=%q", st.Invariant, c.Status, c.PauseReason())
		}
	case "order_count":
		if st.Count == nil {
			t.Fatalf("invariant %s requires count", st.Invariant)
		}
		contractID := e.resolveContractID(ctx, t, st.ClientContractID)
		orders, err := e.st.ListOrders(ctx, e.caller, contractID)
		if err != nil {
			t.Fatalf("invariant %s: %v", st.Invariant, err)
		}
		if len(orders) != *st.Count {
			t.Fatalf("invariant %s: order count = %d, want %d", st.Invariant, len(orders), *st.Count)
		}
	case "fill_count":
		if st.Count == nil {
			t.Fatalf("invariant %s requires count", st.Invariant)
		}
		contractID := e.resolveContractID(ctx, t, st.ClientContractID)
		var n int
		if err := e.st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM pctm_fills f JOIN pctm_orders o ON o.order_id=f.order_id WHERE o.contract_id=?`, contractID).Scan(&n); err != nil {
			t.Fatalf("invariant %s: %v", st.Invariant, err)
		}
		if n != *st.Count {
			t.Fatalf("invariant %s: fill count = %d, want %d", st.Invariant, n, *st.Count)
		}
	case "order_status":
		contractID := e.resolveContractID(ctx, t, st.ClientContractID)
		orders, err := e.st.ListOrders(ctx, e.caller, contractID)
		if err != nil {
			t.Fatalf("invariant %s: %v", st.Invariant, err)
		}
		idx := 0
		if st.OrderIndex != nil {
			idx = *st.OrderIndex
		}
		if idx < 0 || idx >= len(orders) {
			t.Fatalf("invariant %s: order index %d out of range (%d)", st.Invariant, idx, len(orders))
		}
		if string(orders[idx].Status) != st.Status {
			t.Fatalf("invariant %s: order status = %s, want %s", st.Invariant, orders[idx].Status, st.Status)
		}
	case "direction_released":
		c, ok := e.findContract(ctx, t, st.ClientContractID)
		if !ok {
			t.Fatalf("invariant %s: contract not found", st.Invariant)
		}
		var n int
		if err := e.st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM pctm_contract_directions WHERE contract_id=?`, c.ContractID).Scan(&n); err != nil {
			t.Fatalf("invariant %s: %v", st.Invariant, err)
		}
		if n != 0 {
			t.Fatalf("invariant %s: %d direction rows remain", st.Invariant, n)
		}
	case "order_broker_id_unique":
		var duplicates int
		if err := e.st.DB().QueryRowContext(ctx, `SELECT COUNT(*) - COUNT(DISTINCT broker_order_id) FROM pctm_orders WHERE broker_order_id IS NOT NULL`).Scan(&duplicates); err != nil {
			t.Fatalf("invariant %s: %v", st.Invariant, err)
		}
		if duplicates != 0 {
			t.Fatalf("invariant %s: duplicate broker_order_id rows = %d", st.Invariant, duplicates)
		}
	case "audit_present":
		contractID := e.resolveContractID(ctx, t, st.ClientContractID)
		var n int
		if err := e.st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM pctm_audit_logs WHERE contract_id=?`, contractID).Scan(&n); err != nil {
			t.Fatalf("invariant %s: %v", st.Invariant, err)
		}
		if n == 0 {
			t.Fatalf("invariant %s: no audit rows", st.Invariant)
		}
	case "signal_result":
		if string(e.lastSignal.Result) != st.Status {
			t.Fatalf("invariant %s: signal result = %s, want %s", st.Invariant, e.lastSignal.Result, st.Status)
		}
	default:
		t.Fatalf("unknown invariant %q", st.Invariant)
	}
}

func findCrashStep(sc replayScenario) (int, string, error) {
	idx := -1
	at := ""
	for i, st := range sc.Steps {
		if st.Kind == "crash" {
			if idx >= 0 {
				return -1, "", errors.New("multiple crash steps in one scenario")
			}
			idx = i
			at = st.Crash.At
		}
	}
	return idx, at, nil
}

func loadReplayScenario(t *testing.T, path string) replayScenario {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var sc replayScenario
	if err := decodeStrictJSON(raw, &sc); err != nil {
		t.Fatalf("decode scenario %s: %v", path, err)
	}
	if sc.SchemaVersion != 1 || sc.ScenarioID == "" || len(sc.Steps) == 0 {
		t.Fatalf("invalid scenario %s: %+v", path, sc)
	}
	return sc
}

func readCrashState(t *testing.T, path string) replayCrashState {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read crash snapshot: %v", err)
	}
	var st replayCrashState
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("decode crash snapshot: %v", err)
	}
	return st
}

func (e *replayEnv) restoreCrashState(t *testing.T, st replayCrashState) {
	t.Helper()
	e.clk.Set(st.Now)
	methods := make([]brokerfake.Method, 0, len(st.Calls))
	for _, m := range st.Calls {
		methods = append(methods, brokerfake.Method(m))
	}
	e.bf.RestoreCalls(methods)
}

func formatStepIndex(i int) string { return fmt.Sprintf("#%d", i) }
