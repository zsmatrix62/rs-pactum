package engine

import (
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/contract"
)

func NewTestHooks() *hooks { return &hooks{} }

func (e *Engine) SetTestHooks(h *hooks) { e.hooks = h }

func (e *Engine) WaitRecoveredForTest(key contract.AccountKey, timeout time.Duration) bool {
	return e.WaitRecovered(key, timeout)
}
