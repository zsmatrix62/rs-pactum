package tdx

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDialAndExchangeTimeoutsAreBounded(t *testing.T) {
	t.Run("default dialer has timeout", func(t *testing.T) {
		c := New(Config{Addresses: []string{"fake:1"}, Timeout: 37 * time.Millisecond})
		d, ok := c.dialer.(*net.Dialer)
		if !ok || d.Timeout != 37*time.Millisecond {
			t.Fatalf("dialer = %#v", c.dialer)
		}
	})

	t.Run("dial timeout bounded", func(t *testing.T) {
		var dials atomic.Int32
		dial := dialFunc(func(ctx context.Context, network, addr string) (net.Conn, error) {
			dials.Add(1)
			<-ctx.Done()
			return nil, ctx.Err()
		})
		c := New(Config{Addresses: []string{"hang:1"}, Timeout: 40 * time.Millisecond, Dialer: dial})
		start := time.Now()
		_, err := c.Quote(context.Background(), "600519.SH")
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("err = %v, want ErrTimeout", err)
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("dial timeout took %v", elapsed)
		}
		if dials.Load() != 1 {
			t.Fatalf("dials = %d, want 1", dials.Load())
		}
	})

	t.Run("total exchange budget bounded across endpoints", func(t *testing.T) {
		var dials atomic.Int32
		dial := dialFunc(func(ctx context.Context, network, addr string) (net.Conn, error) {
			dials.Add(1)
			<-ctx.Done()
			return nil, ctx.Err()
		})
		addrs := []string{"a:1", "b:2", "c:3", "d:4", "e:5", "f:6"}
		c := New(Config{Addresses: addrs, Timeout: 40 * time.Millisecond, Dialer: dial})
		start := time.Now()
		_, err := c.Quote(context.Background(), "600519.SH")
		elapsed := time.Since(start)
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("err = %v, want ErrTimeout", err)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("exchange took %v, want bounded", elapsed)
		}
		if dials.Load() > 2 {
			t.Fatalf("dials = %d, want at most 2 (bounded budget)", dials.Load())
		}
	})

	t.Run("handshake timeout bounded", func(t *testing.T) {
		dial := dialFunc(func(ctx context.Context, network, addr string) (net.Conn, error) {
			client, server := net.Pipe()
			t.Cleanup(func() { _ = client.Close(); _ = server.Close() })
			// Server accepts the connection but never answers the handshake.
			go func() {
				buf := make([]byte, 256)
				for {
					if _, err := server.Read(buf); err != nil {
						return
					}
				}
			}()
			return client, nil
		})
		c := New(Config{Addresses: []string{"slow:1"}, Timeout: 40 * time.Millisecond, Dialer: dial})
		start := time.Now()
		_, err := c.Quote(context.Background(), "600519.SH")
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("err = %v, want ErrTimeout", err)
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("handshake timeout took %v", elapsed)
		}
	})
}

func TestConcurrentQuotesNotSerialized(t *testing.T) {
	arrivals := make(chan string, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseAll()

	dial := newAddrFakeDialer(t, func(addr string, pkt []byte) []byte {
		if isHandshakePacket(pkt) {
			return responseFrame(nil)
		}
		if packetKind(pkt) == "quotes" {
			select {
			case arrivals <- addr:
			default:
			}
			<-release
			return quoteResponseFor(addr)
		}
		return responseFrame(nil)
	}, nil)
	c := New(Config{Addresses: []string{"a:1", "b:2"}, Dialer: dial})
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			_, err := c.Quote(ctx, "600519.SH")
			errs <- err
		}()
	}
	var got []string
	timeout := time.After(300 * time.Millisecond)
	for i := 0; i < 2; i++ {
		select {
		case addr := <-arrivals:
			got = append(got, addr)
		case <-timeout:
			releaseAll()
			t.Fatalf("quotes serialized; arrivals so far: %v", got)
		}
	}
	releaseAll()
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("quote error: %v", err)
		}
	}
	if len(got) != 2 || got[0] == got[1] {
		t.Fatalf("expected both endpoints used, got %v", got)
	}
}

func TestReloadMergePreservesMemoryCooldown(t *testing.T) {
	clk := &mutableClock{now: time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)}
	store := &memEndpointStore{rows: []Endpoint{
		{Name: "one", Address: "one:1", Enabled: true, Status: string(EndpointUnknown), Priority: 0},
		{Name: "two", Address: "two:2", Enabled: true, Status: string(EndpointUnknown), Priority: 1},
	}}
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
		if addr == "one:1" {
			mu.Lock()
			badDials++
			mu.Unlock()
			return errors.New("dial one failed")
		}
		return nil
	})
	c := New(Config{Store: store, Clock: clk, Dialer: dial})
	defer c.Close()
	if err := c.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Quote(context.Background(), "600519.SH"); err != nil {
		t.Fatalf("quote: %v", err)
	}
	mu.Lock()
	if badDials != 1 {
		t.Fatalf("bad dials = %d", badDials)
	}
	mu.Unlock()

	// Stale DB row: cooldown was already persisted, but a concurrent/stale read
	// must not overwrite the newer in-memory failure state.
	store.mu.Lock()
	store.rows[0].Status = string(EndpointUnknown)
	store.rows[0].CooldownUntil = nil
	store.rows[0].ConsecutiveFailures = 0
	store.rows[0].Name = "one-renamed"
	store.mu.Unlock()
	clk.Advance(10 * time.Second)
	if err := c.Init(context.Background()); err != nil {
		t.Fatalf("re-init: %v", err)
	}
	c.mu.Lock()
	ep := c.endpoints[0]
	c.mu.Unlock()
	if ep.Name != "one-renamed" {
		t.Fatalf("operator name not merged: %+v", ep)
	}
	if ep.CooldownUntil == nil || ep.ConsecutiveFailures != 1 || ep.Status != string(EndpointUnavailable) {
		t.Fatalf("in-memory failure state overwritten: %+v", ep)
	}
	if _, err := c.Quote(context.Background(), "600519.SH"); err != nil {
		t.Fatalf("second quote: %v", err)
	}
	mu.Lock()
	if badDials != 1 {
		t.Fatalf("bad endpoint retried during preserved cooldown: dials=%d", badDials)
	}
	if len(served) != 2 || served[0] != "two:2" || served[1] != "two:2" {
		t.Fatalf("served = %v", served)
	}
	mu.Unlock()
}

func TestSecurityInfoCacheHit(t *testing.T) {
	clk := &mutableClock{now: time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)}
	guizhou := []byte{0xb9, 0xf3, 0xd6, 0xdd, 0xc3, 0xa9, 0xcc, 0xa8}
	body := buildListBody(listRecordSpec{code: "600519", volunit: 100, nameGBK: guizhou, decimalPoint: 2, preClose: 1500.5})
	var listCalls atomic.Int32
	dial := newFakeDialer(t, func(pkt []byte, _ int) []byte {
		if isHandshakePacket(pkt) {
			return responseFrame(nil)
		}
		if packetKind(pkt) == "list" {
			listCalls.Add(1)
			return responseFrame(body)
		}
		return responseFrame(nil)
	})
	c := New(Config{Addresses: []string{"fake:1"}, Clock: clk, Dialer: dial})
	defer c.Close()
	info1, err := c.SecurityInfo(context.Background(), "600519.SH")
	if err != nil {
		t.Fatal(err)
	}
	info2, err := c.SecurityInfo(context.Background(), "600519.SH")
	if err != nil {
		t.Fatal(err)
	}
	if info1 != info2 {
		t.Fatalf("cached info mismatch: %+v vs %+v", info1, info2)
	}
	if got := listCalls.Load(); got != 1 {
		t.Fatalf("list calls = %d, want 1 (cache hit)", got)
	}
	clk.Advance(securityInfoCacheTTL + time.Second)
	if _, err := c.SecurityInfo(context.Background(), "600519.SH"); err != nil {
		t.Fatal(err)
	}
	if got := listCalls.Load(); got != 2 {
		t.Fatalf("list calls after ttl = %d, want 2", got)
	}
}

func TestConcurrentQuoteAndCloseRaceFree(t *testing.T) {
	dial := newAddrFakeDialer(t, func(addr string, pkt []byte) []byte {
		if isHandshakePacket(pkt) {
			return responseFrame(nil)
		}
		if packetKind(pkt) == "quotes" {
			return quoteResponseFor(addr)
		}
		return responseFrame(nil)
	}, nil)
	c := New(Config{Addresses: []string{"a:1", "b:2"}, Dialer: dial})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 15; j++ {
				_, _ = c.Quote(context.Background(), "600519.SH")
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 10; j++ {
			_ = c.Close()
			time.Sleep(time.Millisecond)
		}
	}()
	wg.Wait()
	_ = c.Close()
}
