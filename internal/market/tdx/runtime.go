package tdx

import (
	"context"
	"fmt"
	"strings"
	"time"
)

const (
	// endpointPersistTimeout bounds one background availability write.
	endpointPersistTimeout = 2 * time.Second
	// exchangeBudgetMultiplier bounds one exchange call to a small multiple of
	// the per-attempt timeout, regardless of how many servers are configured.
	exchangeBudgetMultiplier = 2
	securityInfoCacheTTL     = 10 * time.Minute
	securityInfoCacheMax     = 1024
)

// Init loads endpoint candidates from the configured store and seeds an empty
// table. It is safe to call at startup; Quote/SecurityInfo also initialize
// lazily, and fall back to configured/default seeds if the store is unavailable.
func (c *Client) Init(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return c.reloadEndpoints(ctx, true)
}

func (c *Client) needsReloadLocked(force bool) bool {
	if force {
		return true
	}
	if !c.loaded {
		return true
	}
	now := c.clock.Now()
	return now.Before(c.lastLoad) || now.Sub(c.lastLoad) >= endpointRefreshInterval
}

func (c *Client) reloadEndpoints(ctx context.Context, force bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	if c.store == nil {
		if len(c.endpoints) == 0 && len(c.seeds) > 0 {
			c.endpoints = endpointsFromSeeds(c.seeds)
			c.loaded = true
			c.lastLoad = c.clock.Now()
		}
		empty := len(c.endpoints) == 0
		c.mu.Unlock()
		if empty {
			return fmt.Errorf("%w: no address configured", ErrConfig)
		}
		return nil
	}
	if !force && c.reloading && len(c.endpoints) > 0 {
		c.mu.Unlock()
		return nil
	}
	if !force && !c.needsReloadLocked(false) {
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()

	c.reloadMu.Lock()
	defer c.reloadMu.Unlock()

	c.mu.Lock()
	if !force && !c.needsReloadLocked(false) {
		c.mu.Unlock()
		return nil
	}
	c.reloading = true
	now := c.clock.Now()
	seeds := c.seeds
	doSeed := !c.seeded && len(seeds) > 0
	store := c.store
	c.mu.Unlock()

	seededOK := false
	if doSeed {
		if err := store.EnsureTDXServers(ctx, seeds, now); err == nil {
			seededOK = true
		}
	}
	rows, listErr := store.ListTDXServers(ctx)

	var outcomeErr error
	var pruneSlots []*connSlot
	c.mu.Lock()
	if seededOK {
		c.seeded = true
	}
	c.reloading = false
	switch {
	case listErr == nil && len(rows) > 0:
		c.endpoints = mergeEndpoints(rows, c.endpoints)
		c.loaded = true
		c.lastLoad = now
		if len(c.endpoints) > 0 {
			c.nextEndpoint %= len(c.endpoints)
		} else {
			c.nextEndpoint = 0
		}
		pruneSlots = c.detachUnwantedConnsLocked()
	case listErr == nil && len(rows) == 0 && len(seeds) == 0:
		c.endpoints = nil
		c.loaded = true
		c.lastLoad = now
		c.nextEndpoint = 0
		pruneSlots = c.detachUnwantedConnsLocked()
		outcomeErr = fmt.Errorf("%w: no address configured", ErrConfig)
	case listErr != nil && len(c.endpoints) > 0:
		c.loaded = true
		c.lastLoad = now
	case len(seeds) > 0:
		c.endpoints = mergeEndpoints(endpointsFromSeeds(seeds), c.endpoints)
		c.loaded = true
		c.lastLoad = now
		if len(c.endpoints) > 0 {
			c.nextEndpoint %= len(c.endpoints)
		} else {
			c.nextEndpoint = 0
		}
		pruneSlots = c.detachUnwantedConnsLocked()
	case listErr != nil:
		outcomeErr = fmt.Errorf("tdx endpoint store: %w", listErr)
	default:
		outcomeErr = fmt.Errorf("%w: no address configured", ErrConfig)
	}
	c.mu.Unlock()
	c.closeSlots(pruneSlots)
	return outcomeErr
}

// mergeEndpoints keeps operator-managed fields (name/enabled/priority/order)
// from the fresh rows while preserving live in-memory availability state.
func mergeEndpoints(operator, current []Endpoint) []Endpoint {
	byAddr := make(map[string]Endpoint, len(current))
	for _, ep := range current {
		byAddr[ep.Address] = ep
	}
	out := make([]Endpoint, len(operator))
	for i, ep := range operator {
		if cur, ok := byAddr[ep.Address]; ok {
			ep.Status = cur.Status
			ep.ConsecutiveFailures = cur.ConsecutiveFailures
			ep.CooldownUntil = cur.CooldownUntil
			ep.LastCheckedAt = cur.LastCheckedAt
			ep.LastSuccessAt = cur.LastSuccessAt
			ep.LastFailureAt = cur.LastFailureAt
			ep.LatencyMS = cur.LatencyMS
			ep.LastError = cur.LastError
		}
		out[i] = ep
	}
	return out
}

func (c *Client) detachUnwantedConnsLocked() []*connSlot {
	if len(c.conns) == 0 {
		return nil
	}
	keep := make(map[string]struct{}, len(c.endpoints))
	for _, ep := range c.endpoints {
		if ep.Enabled {
			keep[ep.Address] = struct{}{}
		}
	}
	var slots []*connSlot
	for addr, slot := range c.conns {
		if _, ok := keep[addr]; ok {
			continue
		}
		slots = append(slots, slot)
		delete(c.conns, addr)
	}
	return slots
}

func (c *Client) closeSlots(slots []*connSlot) {
	for _, slot := range slots {
		slot.mu.Lock()
		slot.closed = true
		if slot.conn != nil {
			_ = slot.conn.Close()
			slot.conn = nil
		}
		slot.mu.Unlock()
	}
}

func (c *Client) endpointIndexLocked(addr string) int {
	for i := range c.endpoints {
		if c.endpoints[i].Address == addr {
			return i
		}
	}
	return -1
}

func (c *Client) markSuccess(ctx context.Context, addr string, latencyMS int, now time.Time) {
	c.mu.Lock()
	idx := c.endpointIndexLocked(addr)
	if idx < 0 {
		c.mu.Unlock()
		return
	}
	ep := &c.endpoints[idx]
	ep.Status = string(EndpointAvailable)
	ep.ConsecutiveFailures = 0
	ep.CooldownUntil = nil
	ep.LastCheckedAt = timePtr(now)
	ep.LastSuccessAt = timePtr(now)
	ep.LastError = ""
	lat := latencyMS
	if lat < 0 {
		lat = 0
	}
	ep.LatencyMS = &lat
	store := c.store
	c.mu.Unlock()
	if store != nil {
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), endpointPersistTimeout)
		_ = store.RecordTDXServerSuccess(pctx, addr, lat, now)
		cancel()
	}
}

func (c *Client) markFailure(ctx context.Context, addr string, cause error, now time.Time) {
	summary := endpointErrorSummary(cause)
	cooldown := now.Add(endpointFailureCooldown)
	c.mu.Lock()
	idx := c.endpointIndexLocked(addr)
	if idx < 0 {
		c.mu.Unlock()
		return
	}
	ep := &c.endpoints[idx]
	ep.Status = string(EndpointUnavailable)
	ep.ConsecutiveFailures++
	ep.LastCheckedAt = timePtr(now)
	ep.LastFailureAt = timePtr(now)
	ep.CooldownUntil = &cooldown
	ep.LastError = summary
	store := c.store
	c.mu.Unlock()
	if store != nil {
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), endpointPersistTimeout)
		_ = store.RecordTDXServerFailure(pctx, addr, summary, cooldown, now)
		cancel()
	}
}

func endpointErrorSummary(err error) string {
	if err == nil {
		return ""
	}
	s := strings.Join(strings.Fields(err.Error()), " ")
	runes := []rune(s)
	if len(runes) > endpointErrorLimit {
		s = string(runes[:endpointErrorLimit]) + "..."
	}
	return s
}

func elapsedMS(start time.Time) int {
	ms := time.Since(start).Milliseconds()
	if ms < 0 {
		return 0
	}
	if ms > int64(^uint(0)>>1) {
		return int(^uint(0) >> 1)
	}
	return int(ms)
}
