package tdx

import (
	"context"
	"errors"
	"net"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

type mutableClock struct {
	mu  sync.Mutex
	now time.Time
}

func (m *mutableClock) Now() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.now
}

func (m *mutableClock) Advance(d time.Duration) {
	m.mu.Lock()
	m.now = m.now.Add(d)
	m.mu.Unlock()
}

func newAddrFakeDialer(t *testing.T, handler func(addr string, pkt []byte) []byte, fail func(addr string) error) Dialer {
	t.Helper()
	var wg sync.WaitGroup
	var mu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
		wg.Wait()
	})
	return dialFunc(func(ctx context.Context, network, addr string) (net.Conn, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if fail != nil {
			if err := fail(addr); err != nil {
				return nil, err
			}
		}
		client, server := net.Pipe()
		mu.Lock()
		conns = append(conns, client, server)
		mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer server.Close()
			buf := make([]byte, 512)
			for {
				n, err := server.Read(buf)
				if err != nil {
					return
				}
				pkt := append([]byte(nil), buf[:n]...)
				resp := handler(addr, pkt)
				if resp == nil {
					continue
				}
				if _, err := server.Write(resp); err != nil {
					return
				}
			}
		}()
		return client, nil
	})
}

func quoteResponseFor(addr string) []byte {
	price := int64(10000)
	switch addr {
	case "a:1":
		price = 10000
	case "b:2":
		price = 11000
	case "c:3":
		price = 12000
	}
	body := buildQuoteBody(marketSH, "600519", price, 9900, price-1, price+1)
	return responseFrame(body)
}

func TestDefaultServerPool(t *testing.T) {
	seeds := DefaultServerSeeds()
	if len(seeds) != 40 {
		t.Fatalf("default seeds = %d, want 40", len(seeds))
	}
	seen := map[string]struct{}{}
	for i, seed := range seeds {
		if seed.Address == "" || seed.Priority != i {
			t.Fatalf("seed %d = %+v", i, seed)
		}
		if _, dup := seen[seed.Address]; dup {
			t.Fatalf("duplicate default address %s", seed.Address)
		}
		seen[seed.Address] = struct{}{}
	}
	if seeds[0].Address != "117.34.114.18:7709" || seeds[24].Address != "117.34.114.13:7709" {
		t.Fatalf("unexpected seed order: first=%+v backup=%+v", seeds[0], seeds[24])
	}
	got := DefaultAddresses()
	if len(got) != len(seeds) || got[0] != seeds[0].Address || got[len(got)-1] != seeds[len(seeds)-1].Address {
		t.Fatalf("DefaultAddresses mismatch")
	}
}

func TestRoundRobinAcrossHealthyEndpoints(t *testing.T) {
	var mu sync.Mutex
	var served []string
	dial := newAddrFakeDialer(t, func(addr string, pkt []byte) []byte {
		if isHandshakePacket(pkt) {
			return responseFrame(nil)
		}
		if packetKind(pkt) == "quotes" {
			mu.Lock()
			served = append(served, addr)
			mu.Unlock()
			return quoteResponseFor(addr)
		}
		return responseFrame(nil)
	}, nil)
	c := New(Config{Addresses: []string{"a:1", "b:2", "c:3"}, Dialer: dial})
	defer c.Close()
	for i := 0; i < 4; i++ {
		if _, err := c.Quote(context.Background(), "600519.SH"); err != nil {
			t.Fatalf("quote %d: %v", i, err)
		}
	}
	want := []string{"a:1", "b:2", "c:3", "a:1"}
	if !reflect.DeepEqual(served, want) {
		t.Fatalf("round robin served=%v want=%v", served, want)
	}
}

func TestRoundRobinSkipsFailedEndpointAndRetriesAfterCooldown(t *testing.T) {
	clk := &mutableClock{now: time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)}
	var mu sync.Mutex
	badDials := 0
	var served []string
	dial := newAddrFakeDialer(t, func(addr string, pkt []byte) []byte {
		if isHandshakePacket(pkt) {
			return responseFrame(nil)
		}
		if packetKind(pkt) == "quotes" {
			mu.Lock()
			served = append(served, addr)
			mu.Unlock()
			return quoteResponseFor(addr)
		}
		return responseFrame(nil)
	}, func(addr string) error {
		if addr == "bad:1" {
			mu.Lock()
			badDials++
			mu.Unlock()
			return errors.New("connection refused")
		}
		return nil
	})
	c := New(Config{Addresses: []string{"bad:1", "good:2", "good:3"}, Clock: clk, Dialer: dial})
	defer c.Close()
	for i := 0; i < 3; i++ {
		if _, err := c.Quote(context.Background(), "600519.SH"); err != nil {
			t.Fatalf("quote %d: %v", i, err)
		}
	}
	if !reflect.DeepEqual(served, []string{"good:2", "good:3", "good:2"}) {
		t.Fatalf("served=%v", served)
	}
	mu.Lock()
	gotBad := badDials
	mu.Unlock()
	if gotBad != 1 {
		t.Fatalf("bad dials=%d, want 1 during cooldown", gotBad)
	}
	clk.Advance(endpointFailureCooldown + time.Second)
	// The round-robin cursor has moved past bad:1; two calls wrap back to it.
	for i := 0; i < 2; i++ {
		if _, err := c.Quote(context.Background(), "600519.SH"); err != nil {
			t.Fatalf("quote after cooldown %d: %v", i, err)
		}
	}
	mu.Lock()
	gotBad = badDials
	mu.Unlock()
	if gotBad != 2 {
		t.Fatalf("bad dials=%d, want retry after cooldown", gotBad)
	}
}

type memEndpointStore struct {
	mu          sync.Mutex
	rows        []Endpoint
	ensureCalls int
	successes   []string
	failures    []string
	listErr     error
	ensureErr   error
}

func (m *memEndpointStore) EnsureTDXServers(ctx context.Context, seeds []EndpointSeed, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureCalls++
	if m.ensureErr != nil {
		return m.ensureErr
	}
	if len(m.rows) > 0 {
		return nil
	}
	rows := endpointsFromSeeds(seeds)
	for i := range rows {
		rows[i].Status = string(EndpointUnknown)
	}
	m.rows = rows
	return nil
}

func (m *memEndpointStore) ListTDXServers(ctx context.Context) ([]Endpoint, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.listErr != nil {
		return nil, m.listErr
	}
	out := make([]Endpoint, len(m.rows))
	copy(out, m.rows)
	return out, nil
}

func (m *memEndpointStore) RecordTDXServerSuccess(ctx context.Context, address string, latencyMS int, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.successes = append(m.successes, address)
	for i := range m.rows {
		if m.rows[i].Address == address {
			m.rows[i].Status = string(EndpointAvailable)
			m.rows[i].ConsecutiveFailures = 0
			m.rows[i].CooldownUntil = nil
			m.rows[i].LastSuccessAt = timePtr(now)
			m.rows[i].LastCheckedAt = timePtr(now)
			m.rows[i].LastError = ""
			lat := latencyMS
			m.rows[i].LatencyMS = &lat
		}
	}
	return nil
}

func (m *memEndpointStore) RecordTDXServerFailure(ctx context.Context, address, errMsg string, cooldownUntil, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failures = append(m.failures, address)
	for i := range m.rows {
		if m.rows[i].Address == address {
			m.rows[i].Status = string(EndpointUnavailable)
			m.rows[i].ConsecutiveFailures++
			m.rows[i].CooldownUntil = timePtr(cooldownUntil)
			m.rows[i].LastFailureAt = timePtr(now)
			m.rows[i].LastCheckedAt = timePtr(now)
			m.rows[i].LastError = errMsg
		}
	}
	return nil
}

func TestEndpointStoreSeedsLoadsAndMarksAvailability(t *testing.T) {
	clk := &mutableClock{now: time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)}
	store := &memEndpointStore{}
	seeds := []EndpointSeed{
		{Name: "one", Address: "one:1"},
		{Name: "two", Address: "two:2"},
	}
	var mu sync.Mutex
	var served []string
	dial := newAddrFakeDialer(t, func(addr string, pkt []byte) []byte {
		if isHandshakePacket(pkt) {
			return responseFrame(nil)
		}
		if packetKind(pkt) == "quotes" {
			mu.Lock()
			served = append(served, addr)
			mu.Unlock()
			return quoteResponseFor(addr)
		}
		return responseFrame(nil)
	}, nil)
	c := New(Config{Seeds: seeds, Clock: clk, Dialer: dial, Store: store})
	defer c.Close()
	if err := c.Init(context.Background()); err != nil {
		t.Fatalf("init: %v", err)
	}
	if store.ensureCalls != 1 {
		t.Fatalf("ensure calls=%d", store.ensureCalls)
	}
	rows, _ := store.ListTDXServers(context.Background())
	if len(rows) != 2 || rows[0].Name != "one" || rows[1].Name != "two" || !rows[0].Enabled || rows[0].Status != string(EndpointUnknown) {
		t.Fatalf("seeded rows=%+v", rows)
	}
	if _, err := c.Quote(context.Background(), "600519.SH"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Quote(context.Background(), "600519.SH"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(served, []string{"one:1", "two:2"}) {
		t.Fatalf("served=%v", served)
	}
	rows, _ = store.ListTDXServers(context.Background())
	if rows[0].Status != string(EndpointAvailable) || rows[1].Status != string(EndpointAvailable) || rows[0].LastSuccessAt == nil || rows[0].LatencyMS == nil {
		t.Fatalf("success marks=%+v", rows)
	}
	if len(store.successes) != 2 || store.successes[0] != "one:1" || store.successes[1] != "two:2" {
		t.Fatalf("success log=%v", store.successes)
	}
	// Re-init must not reseed an existing table.
	if err := c.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	if store.ensureCalls != 1 {
		t.Fatalf("ensure calls after re-init=%d", store.ensureCalls)
	}
}

func TestEndpointStoreFailureMarksAndSkipsEndpoint(t *testing.T) {
	clk := &mutableClock{now: time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)}
	store := &memEndpointStore{}
	dial := newAddrFakeDialer(t, func(addr string, pkt []byte) []byte {
		if isHandshakePacket(pkt) {
			return responseFrame(nil)
		}
		return quoteResponseFor(addr)
	}, func(addr string) error {
		if addr == "one:1" {
			return errors.New("dial " + addr + " failed")
		}
		return nil
	})
	c := New(Config{Seeds: []EndpointSeed{{Name: "one", Address: "one:1"}, {Name: "two", Address: "two:2"}}, Clock: clk, Dialer: dial, Store: store})
	defer c.Close()
	if _, err := c.Quote(context.Background(), "600519.SH"); err != nil {
		t.Fatalf("quote: %v", err)
	}
	rows, _ := store.ListTDXServers(context.Background())
	if rows[0].Status != string(EndpointUnavailable) || rows[0].ConsecutiveFailures != 1 || rows[0].CooldownUntil == nil || !strings.Contains(rows[0].LastError, "one:1") {
		t.Fatalf("failed row=%+v", rows[0])
	}
	if rows[1].Status != string(EndpointAvailable) {
		t.Fatalf("healthy row=%+v", rows[1])
	}
	if len(store.failures) != 1 || store.failures[0] != "one:1" {
		t.Fatalf("failure log=%v", store.failures)
	}
}

func TestEndpointStoreDisabledAndRefresh(t *testing.T) {
	clk := &mutableClock{now: time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)}
	store := &memEndpointStore{rows: []Endpoint{
		{Name: "one", Address: "one:1", Enabled: true, Status: string(EndpointUnknown), Priority: 0},
		{Name: "two", Address: "two:2", Enabled: true, Status: string(EndpointUnknown), Priority: 1},
	}}
	var served []string
	var mu sync.Mutex
	dial := newAddrFakeDialer(t, func(addr string, pkt []byte) []byte {
		if isHandshakePacket(pkt) {
			return responseFrame(nil)
		}
		if packetKind(pkt) == "quotes" {
			mu.Lock()
			served = append(served, addr)
			mu.Unlock()
			return quoteResponseFor(addr)
		}
		return responseFrame(nil)
	}, nil)
	c := New(Config{Store: store, Clock: clk, Dialer: dial})
	defer c.Close()
	if _, err := c.Quote(context.Background(), "600519.SH"); err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	store.rows[1].Enabled = false
	store.mu.Unlock()
	clk.Advance(endpointRefreshInterval + time.Second)
	if _, err := c.Quote(context.Background(), "600519.SH"); err != nil {
		t.Fatal(err)
	}
	if len(served) != 2 || served[0] != "one:1" || served[1] != "one:1" {
		t.Fatalf("served=%v, want disabled two skipped", served)
	}
}

func TestEndpointStoreFallbackAndEmptyError(t *testing.T) {
	store := &memEndpointStore{listErr: errors.New("db down")}
	dial := newAddrFakeDialer(t, func(addr string, pkt []byte) []byte {
		if isHandshakePacket(pkt) {
			return responseFrame(nil)
		}
		return quoteResponseFor(addr)
	}, nil)
	c := New(Config{Seeds: []EndpointSeed{{Address: "one:1"}}, Dialer: dial, Store: store})
	defer c.Close()
	if _, err := c.Quote(context.Background(), "600519.SH"); err != nil {
		t.Fatalf("fallback quote: %v", err)
	}

	empty := &memEndpointStore{listErr: errors.New("db down")}
	c2 := New(Config{Store: empty})
	if err := c2.Init(context.Background()); err == nil {
		t.Fatal("expected error for empty store without seeds")
	}
	if _, err := c2.Quote(context.Background(), "600519.SH"); err == nil {
		t.Fatal("expected quote error for empty store without seeds")
	}
}

func TestResolveConfiguredAddressesMultiple(t *testing.T) {
	addrs, err := resolveAddresses(Config{Addresses: []string{"tcp://a:7709", "b:7709", "a:7709"}})
	if err != nil || !reflect.DeepEqual(addrs, []string{"a:7709", "b:7709"}) {
		t.Fatalf("addrs=%v err=%v", addrs, err)
	}
	c := New(Config{Addresses: []string{"a:7709"}})
	if len(c.endpoints) != 1 || c.endpoints[0].Address != "a:7709" {
		t.Fatalf("endpoint=%+v", c.endpoints)
	}
}
