package clock

import "time"

// Clock is the injectable time source for all business logic and tests.
type Clock interface {
	Now() time.Time
	NewTicker(d time.Duration) Ticker
	After(d time.Duration) <-chan time.Time
}

type Ticker interface {
	C() <-chan time.Time
	Stop()
}

type realClock struct{}

func System() Clock { return realClock{} }

func (realClock) Now() time.Time { return time.Now() }

func (realClock) NewTicker(d time.Duration) Ticker { return realTicker{t: time.NewTicker(d)} }

func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

type realTicker struct{ t *time.Ticker }

func (r realTicker) C() <-chan time.Time { return r.t.C }
func (r realTicker) Stop()               { r.t.Stop() }

// Fake is a deterministic clock for tests.
type Fake struct {
	now time.Time
	// After channels are fired when Advance passes their deadline.
	waiters []waiter
}

type waiter struct {
	at time.Time
	ch chan time.Time
}

func NewFake(now time.Time) *Fake { return &Fake{now: now} }

func (f *Fake) Now() time.Time { return f.now }

func (f *Fake) Set(t time.Time) { f.now = t; f.fire() }

func (f *Fake) Advance(d time.Duration) { f.now = f.now.Add(d); f.fire() }

func (f *Fake) fire() {
	kept := f.waiters[:0]
	for _, w := range f.waiters {
		if !w.at.After(f.now) {
			select {
			case w.ch <- f.now:
			default:
			}
		} else {
			kept = append(kept, w)
		}
	}
	f.waiters = kept
}

func (f *Fake) After(d time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	at := f.now.Add(d)
	if !at.After(f.now) {
		ch <- f.now
		return ch
	}
	f.waiters = append(f.waiters, waiter{at: at, ch: ch})
	return ch
}

func (f *Fake) NewTicker(d time.Duration) Ticker {
	if d <= 0 {
		d = time.Second
	}
	return &fakeTicker{f: f, d: d, ch: make(chan time.Time, 1), next: f.now.Add(d)}
}

type fakeTicker struct {
	f    *Fake
	d    time.Duration
	ch   chan time.Time
	next time.Time
}

func (t *fakeTicker) C() <-chan time.Time { return t.ch }
func (t *fakeTicker) Stop()               {}
