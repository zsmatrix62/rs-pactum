package store

import "context"

// Hooks are test-only crash injection callbacks. Production leaves them nil.
type Hooks struct {
	BeforeCreateContractCommit              func()
	AfterCreateContractCommitBeforeResponse func()
	BeforeSignalAcceptCommit                func()
	AfterSignalAcceptCommit                 func()
	AfterFillWriteBeforeCommit              func()
	AfterFillCommit                         func()
	BeforeTerminalReleaseCommit             func()
	AfterTerminalReleaseCommit              func()
	BeforeReclaimCommit                     func()
}

type hooksKey struct{}

// WithHooks attaches test-only hooks to ctx.
func WithHooks(ctx context.Context, h *Hooks) context.Context {
	if h == nil {
		return ctx
	}
	return context.WithValue(ctx, hooksKey{}, h)
}

func hooksFrom(ctx context.Context) *Hooks {
	if ctx == nil {
		return nil
	}
	h, _ := ctx.Value(hooksKey{}).(*Hooks)
	return h
}

func runHook(fn func()) {
	if fn != nil {
		fn()
	}
}

func hookField(ctx context.Context, pick func(*Hooks) func()) func() {
	h := hooksFrom(ctx)
	if h == nil {
		return nil
	}
	return pick(h)
}
