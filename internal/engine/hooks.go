package engine

import (
	"context"

	"github.com/zsmatrix62/rs-pactum/internal/store"
)

// hooks are test-only crash/observation injection points. Production leaves nil.
type hooks struct {
	BeforeCreateContractCommit              func()
	AfterCreateContractCommitBeforeResponse func()
	BeforeSignalAcceptCommit                func()
	AfterSignalAcceptCommit                 func()
	AfterSubmitStartedBeforeBrokerCall      func()
	AfterBrokerAcceptBeforeResultCommit     func()
	AfterSubmitResultCommitBeforeResponse   func()
	AfterFillWriteBeforeCommit              func()
	AfterFillCommit                         func()
	BeforeTerminalReleaseCommit             func()
	AfterTerminalReleaseCommit              func()
	BeforeReclaimCommit                     func()
}

func (e *Engine) withHooks(ctx context.Context) context.Context {
	h := e.hooks
	if h == nil {
		return ctx
	}
	return store.WithHooks(ctx, &store.Hooks{
		BeforeCreateContractCommit:              h.BeforeCreateContractCommit,
		AfterCreateContractCommitBeforeResponse: h.AfterCreateContractCommitBeforeResponse,
		BeforeSignalAcceptCommit:                h.BeforeSignalAcceptCommit,
		AfterSignalAcceptCommit:                 h.AfterSignalAcceptCommit,
		AfterFillWriteBeforeCommit:              h.AfterFillWriteBeforeCommit,
		AfterFillCommit:                         h.AfterFillCommit,
		BeforeTerminalReleaseCommit:             h.BeforeTerminalReleaseCommit,
		AfterTerminalReleaseCommit:              h.AfterTerminalReleaseCommit,
		BeforeReclaimCommit:                     h.BeforeReclaimCommit,
	})
}

func (e *Engine) callHook(pick func(*hooks) func()) {
	if e.hooks == nil {
		return
	}
	if fn := pick(e.hooks); fn != nil {
		fn()
	}
}
