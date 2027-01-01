package fake

import (
	"context"
	"sync"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
)

type Method string

const (
	MethodLogin    Method = "Login"
	MethodRenew    Method = "Renew"
	MethodSnapshot Method = "Snapshot"
	MethodOrders   Method = "Orders"
	MethodTrades   Method = "Trades"
	MethodSubmit   Method = "Submit"
	MethodCancel   Method = "Cancel"
)

type Call struct {
	Seq    int
	Method Method
	Req    any
	At     time.Time
}

type LoginResp struct {
	State broker.SessionState
	Err   error
}

type RenewResp struct {
	State broker.SessionState
	Err   error
}

type SnapshotResp struct {
	Snap broker.AccountSnapshot
	Err  error
}

type OrdersResp struct {
	List broker.OrderList
	Err  error
}

type TradesResp struct {
	List broker.TradeList
	Err  error
}

type SubmitResp struct {
	Result broker.SubmitResult
	Err    error
}

type CancelResp struct {
	Result broker.CancelResult
	Err    error
}

type Fake struct {
	mu       sync.Mutex
	kind     broker.BrokerKind
	caps     broker.Capabilities
	state    broker.SessionState
	logins   []LoginResp
	renews   []RenewResp
	snaps    []SnapshotResp
	orders   []OrdersResp
	trades   []TradesResp
	submits  []SubmitResp
	cancels  []CancelResp
	calls    []Call
	seq      int
	blocks   map[Method]chan struct{}
	nextFunc func(m Method, req any)
	strict   bool
}

func New(kind broker.BrokerKind, caps broker.Capabilities) *Fake {
	return &Fake{kind: kind, caps: caps, blocks: make(map[Method]chan struct{}), state: broker.SessionState{Status: broker.SessionOffline}}
}

func (f *Fake) Kind() broker.BrokerKind           { return f.kind }
func (f *Fake) Capabilities() broker.Capabilities { return f.caps }

// SetStrict makes calls with an empty script queue fail instead of
// returning permissive defaults. Default behavior remains permissive.
func (f *Fake) SetStrict(enabled bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.strict = enabled
}

func (f *Fake) unscriptedLocked(m Method) error {
	return &broker.BrokerError{Kind: broker.ErrOther, RawSummary: "fake: no scripted " + string(m) + " response"}
}

func (f *Fake) SetState(s broker.SessionState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state = s
}

func (f *Fake) SessionState() broker.SessionState {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state
}

func (f *Fake) EnqueueLogin(r LoginResp) { f.mu.Lock(); f.logins = append(f.logins, r); f.mu.Unlock() }
func (f *Fake) EnqueueRenew(r RenewResp) { f.mu.Lock(); f.renews = append(f.renews, r); f.mu.Unlock() }
func (f *Fake) EnqueueSnapshot(r SnapshotResp) {
	f.mu.Lock()
	f.snaps = append(f.snaps, r)
	f.mu.Unlock()
}
func (f *Fake) EnqueueOrders(r OrdersResp) {
	f.mu.Lock()
	f.orders = append(f.orders, r)
	f.mu.Unlock()
}
func (f *Fake) EnqueueTrades(r TradesResp) {
	f.mu.Lock()
	f.trades = append(f.trades, r)
	f.mu.Unlock()
}
func (f *Fake) EnqueueSubmit(r SubmitResp) {
	f.mu.Lock()
	f.submits = append(f.submits, r)
	f.mu.Unlock()
}
func (f *Fake) EnqueueCancel(r CancelResp) {
	f.mu.Lock()
	f.cancels = append(f.cancels, r)
	f.mu.Unlock()
}

func (f *Fake) Block(m Method) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.blocks[m]; !ok {
		f.blocks[m] = make(chan struct{})
	}
}

func (f *Fake) Release(m Method) {
	f.mu.Lock()
	ch, ok := f.blocks[m]
	if ok {
		delete(f.blocks, m)
	}
	f.mu.Unlock()
	if ok {
		close(ch)
	}
}

func (f *Fake) OnCall(fn func(m Method, req any)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextFunc = fn
}

func (f *Fake) record(m Method, req any) <-chan struct{} {
	f.mu.Lock()
	f.seq++
	f.calls = append(f.calls, Call{Seq: f.seq, Method: m, Req: req, At: time.Now()})
	ch := f.blocks[m]
	fn := f.nextFunc
	f.mu.Unlock()
	if fn != nil {
		fn(m, req)
	}
	return ch
}

func (f *Fake) wait(ctx context.Context, ch <-chan struct{}) error {
	if ch == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-ch:
		return nil
	}
}

func (f *Fake) Calls() []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Call, len(f.calls))
	copy(out, f.calls)
	return out
}

func (f *Fake) RestoreCalls(methods []Method) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range methods {
		f.seq++
		f.calls = append(f.calls, Call{Seq: f.seq, Method: m})
	}
}

func (f *Fake) CallsOf(m Method) []Call {
	all := f.Calls()
	var out []Call
	for _, c := range all {
		if c.Method == m {
			out = append(out, c)
		}
	}
	return out
}

func (f *Fake) Login(ctx context.Context, req broker.LoginRequest) (broker.SessionState, error) {
	ch := f.record(MethodLogin, req)
	if err := f.wait(ctx, ch); err != nil {
		return broker.SessionState{}, &broker.BrokerError{Kind: broker.ErrTransport, MaybeSent: false}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var r LoginResp
	if len(f.logins) > 0 {
		r = f.logins[0]
		f.logins = f.logins[1:]
	} else if f.strict {
		return broker.SessionState{}, f.unscriptedLocked(MethodLogin)
	} else {
		r = LoginResp{State: broker.SessionState{Status: broker.SessionOnline}}
	}
	if r.Err != nil {
		return r.State, r.Err
	}
	f.state = r.State
	return r.State, nil
}

func (f *Fake) Renew(ctx context.Context, req broker.RenewRequest) (broker.SessionState, error) {
	ch := f.record(MethodRenew, req)
	if err := f.wait(ctx, ch); err != nil {
		return broker.SessionState{}, &broker.BrokerError{Kind: broker.ErrTransport}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var r RenewResp
	if len(f.renews) > 0 {
		r = f.renews[0]
		f.renews = f.renews[1:]
	} else if f.strict {
		return broker.SessionState{}, f.unscriptedLocked(MethodRenew)
	} else {
		r = RenewResp{State: f.state}
	}
	if r.Err != nil {
		return f.state, r.Err
	}
	f.state = r.State
	return r.State, nil
}

func (f *Fake) Snapshot(ctx context.Context) (broker.AccountSnapshot, error) {
	ch := f.record(MethodSnapshot, struct{}{})
	if err := f.wait(ctx, ch); err != nil {
		return broker.AccountSnapshot{}, &broker.BrokerError{Kind: broker.ErrTransport}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var r SnapshotResp
	if len(f.snaps) > 0 {
		r = f.snaps[0]
		f.snaps = f.snaps[1:]
	} else if f.strict {
		return broker.AccountSnapshot{}, f.unscriptedLocked(MethodSnapshot)
	} else {
		r = SnapshotResp{Snap: broker.AccountSnapshot{}}
	}
	return r.Snap, r.Err
}

func (f *Fake) Orders(ctx context.Context, q broker.OrderQuery) (broker.OrderList, error) {
	ch := f.record(MethodOrders, q)
	if err := f.wait(ctx, ch); err != nil {
		return broker.OrderList{}, &broker.BrokerError{Kind: broker.ErrTransport}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var r OrdersResp
	if len(f.orders) > 0 {
		r = f.orders[0]
		f.orders = f.orders[1:]
	} else if f.strict {
		return broker.OrderList{}, f.unscriptedLocked(MethodOrders)
	} else {
		r = OrdersResp{List: broker.OrderList{Complete: true}}
	}
	return r.List, r.Err
}

func (f *Fake) Trades(ctx context.Context, q broker.TradeQuery) (broker.TradeList, error) {
	ch := f.record(MethodTrades, q)
	if err := f.wait(ctx, ch); err != nil {
		return broker.TradeList{}, &broker.BrokerError{Kind: broker.ErrTransport}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var r TradesResp
	if len(f.trades) > 0 {
		r = f.trades[0]
		f.trades = f.trades[1:]
	} else if f.strict {
		return broker.TradeList{}, f.unscriptedLocked(MethodTrades)
	} else {
		r = TradesResp{List: broker.TradeList{Complete: true}}
	}
	return r.List, r.Err
}

func (f *Fake) Submit(ctx context.Context, req broker.OrderRequest) (broker.SubmitResult, error) {
	ch := f.record(MethodSubmit, req)
	if err := f.wait(ctx, ch); err != nil {
		return broker.SubmitResult{}, &broker.BrokerError{Kind: broker.ErrTransport, MaybeSent: true}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var r SubmitResp
	if len(f.submits) > 0 {
		r = f.submits[0]
		f.submits = f.submits[1:]
	} else if f.strict {
		return broker.SubmitResult{}, f.unscriptedLocked(MethodSubmit)
	} else {
		r = SubmitResp{Result: broker.SubmitResult{Outcome: broker.SubmitAccepted, Ref: broker.OrderRef{ID: "fake-1", Symbol: req.Symbol}}}
	}
	return r.Result, r.Err
}

func (f *Fake) Cancel(ctx context.Context, ref broker.OrderRef) (broker.CancelResult, error) {
	ch := f.record(MethodCancel, ref)
	if err := f.wait(ctx, ch); err != nil {
		return broker.CancelResult{}, &broker.BrokerError{Kind: broker.ErrTransport, MaybeSent: true}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var r CancelResp
	if len(f.cancels) > 0 {
		r = f.cancels[0]
		f.cancels = f.cancels[1:]
	} else if f.strict {
		return broker.CancelResult{}, f.unscriptedLocked(MethodCancel)
	} else {
		r = CancelResp{Result: broker.CancelResult{Outcome: broker.CancelSubmitted}}
	}
	return r.Result, r.Err
}

var _ broker.Broker = (*Fake)(nil)
