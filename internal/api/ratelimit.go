package api

import (
	"container/list"
	"context"
	"crypto/rand"
	"encoding/hex"
	"math"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/clock"
)

type bucket struct {
	key      string
	tokens   float64
	last     time.Time
	lastSeen time.Time
	elem     *list.Element
}

type RateLimiter struct {
	mu       sync.Mutex
	buckets  map[string]*bucket
	order    *list.List
	capacity int
	idleTTL  time.Duration
	clk      clock.Clock
}

func NewRateLimiter(capacity int, idleTTL time.Duration, clk clock.Clock) *RateLimiter {
	if capacity <= 0 {
		capacity = 10000
	}
	if idleTTL <= 0 {
		idleTTL = 15 * time.Minute
	}
	if clk == nil {
		clk = clock.System()
	}
	return &RateLimiter{buckets: make(map[string]*bucket), order: list.New(), capacity: capacity, idleTTL: idleTTL, clk: clk}
}

func (rl *RateLimiter) Allow(key string, perMinute, burst int) (bool, time.Duration) {
	if perMinute <= 0 || burst <= 0 {
		return true, 0
	}
	now := rl.clk.Now()
	rl.mu.Lock()
	defer rl.mu.Unlock()
	rl.pruneLocked(now)
	b := rl.buckets[key]
	rate := float64(perMinute) / 60.0
	if b == nil {
		if len(rl.buckets) >= rl.capacity {
			// Evict least recently used entry.
			front := rl.order.Front()
			if front != nil {
				old := front.Value.(*bucket)
				delete(rl.buckets, old.key)
				rl.order.Remove(front)
			}
		}
		b = &bucket{key: key, tokens: float64(burst), last: now, lastSeen: now}
		b.elem = rl.order.PushBack(b)
		rl.buckets[key] = b
	} else {
		elapsed := now.Sub(b.last).Seconds()
		if elapsed > 0 {
			b.tokens += elapsed * rate
			if b.tokens > float64(burst) {
				b.tokens = float64(burst)
			}
		}
		b.last = now
		b.lastSeen = now
		rl.order.MoveToBack(b.elem)
	}
	if b.tokens >= 1.0 {
		b.tokens -= 1.0
		return true, 0
	}
	need := (1.0 - b.tokens) / rate
	if need < 0 {
		need = 0
	}
	return false, time.Duration(math.Ceil(need*1000)) * time.Millisecond
}

func (rl *RateLimiter) pruneLocked(now time.Time) {
	for {
		front := rl.order.Front()
		if front == nil {
			return
		}
		b := front.Value.(*bucket)
		if now.Sub(b.lastSeen) < rl.idleTTL {
			return
		}
		delete(rl.buckets, b.key)
		rl.order.Remove(front)
	}
}

type requestIDKey struct{}
type callerIDKey struct{}
type trustedProxyConfig struct {
	nets []*net.IPNet
}

func newTrustedProxies(cidrs []string) trustedProxyConfig {
	var out trustedProxyConfig
	for _, c := range cidrs {
		_, ipnet, err := net.ParseCIDR(c)
		if err == nil {
			out.nets = append(out.nets, ipnet)
		}
	}
	return out
}

func (tp trustedProxyConfig) isTrusted(ip net.IP) bool {
	for _, n := range tp.nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// clientIP parses X-Forwarded-For from right to left, skipping trusted proxies.
func (tp trustedProxyConfig) clientIP(r *http.Request) string {
	peerHost, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		peerHost = r.RemoteAddr
	}
	peer := net.ParseIP(peerHost)
	if peer == nil {
		return peerHost
	}
	if !tp.isTrusted(peer) {
		return peer.String()
	}
	xff := r.Header.Get("X-Forwarded-For")
	if xff == "" {
		return peer.String()
	}
	parts := strings.Split(xff, ",")
	for i := len(parts) - 1; i >= 0; i-- {
		s := strings.TrimSpace(parts[i])
		ip := net.ParseIP(s)
		if ip == nil {
			continue
		}
		if tp.isTrusted(ip) {
			continue
		}
		return ip.String()
	}
	return peer.String()
}

func randomRequestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "req_fallback"
	}
	return "req_" + hex.EncodeToString(b[:])
}

func requestIDFrom(ctx context.Context) string {
	if v, ok := ctx.Value(requestIDKey{}).(string); ok {
		return v
	}
	return ""
}
