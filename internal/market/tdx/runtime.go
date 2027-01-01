package tdx

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Init loads endpoint candidates from the configured store and seeds an empty
// table. It is safe to call at startup; Quote/SecurityInfo also initialize
// lazily, and fall back to configured/default seeds if the store is unavailable.
func (c *Client) Init(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reloadEndpointsLocked(ctx, true)
}

func (c *Client) reloadEndpointsLocked(ctx context.Context, force bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if c.store == nil {
		if len(c.endpoints) == 0 && len(c.seeds) > 0 {
			c.endpoints = endpointsFromSeeds(c.seeds)
			c.loaded = true
			c.lastLoad = c.clock.Now()
		}
		if len(c.endpoints) == 0 {
			return fmt.Errorf("%w: no address configured", ErrConfig)
		}
		return nil
	}
	now := c.clock.Now()
	if !force && c.loaded && !now.Before(c.lastLoad) && now.Sub(c.lastLoad) < endpointRefreshInterval {
		return nil
	}
	if !c.seeded && len(c.seeds) > 0 {
		if err := c.store.EnsureTDXServers(ctx, c.seeds, now); err == nil {
			c.seeded = true
		}
	}
	rows, err := c.store.ListTDXServers(ctx)
	if err == nil && len(rows) > 0 {
		c.endpoints = rows
		c.loaded = true
		c.lastLoad = now
		if len(c.endpoints) > 0 {
			c.nextEndpoint %= len(c.endpoints)
		} else {
			c.nextEndpoint = 0
		}
		c.pruneConnsLocked()
		return nil
	}
	if err == nil && len(rows) == 0 && len(c.seeds) == 0 {
		c.endpoints = nil
		c.loaded = true
		c.lastLoad = now
		c.pruneConnsLocked()
		return fmt.Errorf("%w: no address configured", ErrConfig)
	}
	if err != nil && len(c.endpoints) > 0 {
		c.loaded = true
		c.lastLoad = now
		return nil
	}
	if len(c.seeds) > 0 {
		c.endpoints = endpointsFromSeeds(c.seeds)
		c.loaded = true
		c.lastLoad = now
		if len(c.endpoints) > 0 {
			c.nextEndpoint %= len(c.endpoints)
		}
		c.pruneConnsLocked()
		return nil
	}
	if err != nil {
		return fmt.Errorf("tdx endpoint store: %w", err)
	}
	return fmt.Errorf("%w: no address configured", ErrConfig)
}

func (c *Client) pruneConnsLocked() {
	if len(c.conns) == 0 {
		return
	}
	keep := make(map[string]struct{}, len(c.endpoints))
	for _, ep := range c.endpoints {
		if ep.Enabled {
			keep[ep.Address] = struct{}{}
		}
	}
	for addr, conn := range c.conns {
		if _, ok := keep[addr]; ok {
			continue
		}
		_ = conn.Close()
		delete(c.conns, addr)
	}
}

func (c *Client) candidateIndicesLocked(now time.Time) []int {
	n := len(c.endpoints)
	if n == 0 {
		return nil
	}
	start := c.nextEndpoint % n
	if start < 0 {
		start = 0
	}
	order := make([]int, 0, n)
	for i := 0; i < n; i++ {
		order = append(order, (start+i)%n)
	}
	usable := make([]int, 0, n)
	enabled := make([]int, 0, n)
	for _, idx := range order {
		ep := c.endpoints[idx]
		if !ep.Enabled {
			continue
		}
		enabled = append(enabled, idx)
		if ep.CooldownUntil != nil && now.Before(*ep.CooldownUntil) {
			continue
		}
		usable = append(usable, idx)
	}
	if len(usable) > 0 {
		return usable
	}
	return enabled
}

func (c *Client) markSuccessLocked(ctx context.Context, idx int, latencyMS int, now time.Time) {
	if idx < 0 || idx >= len(c.endpoints) {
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
	if c.store != nil {
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		_ = c.store.RecordTDXServerSuccess(pctx, ep.Address, lat, now)
		cancel()
	}
}

func (c *Client) markFailureLocked(ctx context.Context, idx int, cause error, now time.Time) {
	if idx < 0 || idx >= len(c.endpoints) {
		return
	}
	ep := &c.endpoints[idx]
	ep.Status = string(EndpointUnavailable)
	ep.ConsecutiveFailures++
	ep.LastCheckedAt = timePtr(now)
	ep.LastFailureAt = timePtr(now)
	cooldown := now.Add(endpointFailureCooldown)
	ep.CooldownUntil = &cooldown
	summary := endpointErrorSummary(cause)
	ep.LastError = summary
	if c.store != nil {
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		_ = c.store.RecordTDXServerFailure(pctx, ep.Address, summary, cooldown, now)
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
