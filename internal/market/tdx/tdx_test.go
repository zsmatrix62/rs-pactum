package tdx

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/market"
)

type fakeClock struct{ now time.Time }

func (f fakeClock) Now() time.Time { return f.now }

type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

func (f dialFunc) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return f(ctx, network, addr)
}

func encodePrice(v int64) []byte {
	neg := v < 0
	mag := uint64(v)
	if neg {
		mag = uint64(-v)
	}
	first := byte(mag & 0x3F)
	if neg {
		first |= 0x40
	}
	mag >>= 6
	if mag > 0 {
		first |= 0x80
	}
	out := []byte{first}
	for mag > 0 {
		b := byte(mag & 0x7F)
		mag >>= 7
		if mag > 0 {
			b |= 0x80
		}
		out = append(out, b)
	}
	return out
}

func responseFrame(body []byte) []byte {
	return rawFrame(body, len(body))
}

func rawFrame(wireBody []byte, unzipLen int) []byte {
	h := make([]byte, responseHeaderSize)
	binary.LittleEndian.PutUint16(h[12:14], uint16(len(wireBody)))
	binary.LittleEndian.PutUint16(h[14:16], uint16(unzipLen))
	return append(h, wireBody...)
}

func compressedResponseFrame(t *testing.T, body []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	if _, err := zw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	var out []byte
	if len(buf.Bytes()) == len(body) {
		// Force the compressed branch even if sizes happened to match.
		body = append(append([]byte{}, body...), 0)
		buf.Reset()
		zw = zlib.NewWriter(&buf)
		if _, err := zw.Write(body); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
	}
	out = rawFrame(buf.Bytes(), len(body))
	return out
}

func buildQuoteBody(marketCode uint8, code string, priceRaw, lastCloseRaw, bid1Raw, ask1Raw int64) []byte {
	body := make([]byte, 4)
	binary.LittleEndian.PutUint16(body[2:4], 1)
	body = append(body, marketCode)
	body = append(body, []byte(code)...)
	body = binary.LittleEndian.AppendUint16(body, 7) // active1
	body = append(body, encodePrice(priceRaw)...)
	body = append(body, encodePrice(lastCloseRaw-priceRaw)...)
	body = append(body, encodePrice(0)...)           // open
	body = append(body, encodePrice(0)...)           // high
	body = append(body, encodePrice(0)...)           // low
	body = append(body, encodePrice(0)...)           // reversed0
	body = append(body, encodePrice(0)...)           // reversed1
	body = append(body, encodePrice(100)...)         // vol
	body = append(body, encodePrice(0)...)           // cur_vol
	body = binary.LittleEndian.AppendUint32(body, 0) // amount
	body = append(body, encodePrice(0)...)           // s_vol
	body = append(body, encodePrice(0)...)           // b_vol
	body = append(body, encodePrice(0)...)           // reversed2
	body = append(body, encodePrice(0)...)           // reversed3
	body = append(body, encodePrice(bid1Raw-priceRaw)...)
	body = append(body, encodePrice(ask1Raw-priceRaw)...)
	body = append(body, encodePrice(0)...) // bid_vol1
	body = append(body, encodePrice(0)...) // ask_vol1
	for i := 1; i < 5; i++ {
		for j := 0; j < 4; j++ {
			body = append(body, encodePrice(0)...)
		}
	}
	body = binary.LittleEndian.AppendUint16(body, 0) // reversed4
	for i := 0; i < 4; i++ {
		body = append(body, encodePrice(0)...)
	}
	body = binary.LittleEndian.AppendUint16(body, 0) // reversed9
	body = binary.LittleEndian.AppendUint16(body, 0) // active2
	return body
}

type listRecordSpec struct {
	code         string
	volunit      uint16
	nameGBK      []byte
	decimalPoint uint8
	preClose     float32
}

func buildListBody(specs ...listRecordSpec) []byte {
	body := make([]byte, 2)
	binary.LittleEndian.PutUint16(body, uint16(len(specs)))
	for _, s := range specs {
		rec := make([]byte, securityRecordSize)
		copy(rec[0:6], s.code)
		binary.LittleEndian.PutUint16(rec[6:8], s.volunit)
		copy(rec[8:16], s.nameGBK)
		rec[20] = s.decimalPoint
		binary.LittleEndian.PutUint32(rec[21:25], math.Float32bits(s.preClose))
		body = append(body, rec...)
	}
	return body
}

func isHandshakePacket(pkt []byte) bool {
	return len(pkt) >= 4 && pkt[2] == 0x18 && (pkt[3] == 0x93 || pkt[3] == 0x94 || pkt[3] == 0x99)
}

func packetKind(pkt []byte) string {
	if isHandshakePacket(pkt) {
		return "handshake"
	}
	if len(pkt) >= 4 && pkt[2] == 0x18 && pkt[3] == 0x64 {
		return "list"
	}
	if len(pkt) >= 4 && pkt[2] == 0x20 && pkt[3] == 0x63 {
		return "quotes"
	}
	return "unknown"
}

type fakeHandler func(pkt []byte, reqIndex int) []byte

func newFakeDialer(t *testing.T, handler fakeHandler) Dialer {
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
	dial := dialFunc(func(ctx context.Context, network, addr string) (net.Conn, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		client, server := net.Pipe()
		mu.Lock()
		conns = append(conns, client, server)
		mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer server.Close()
			buf := make([]byte, 256)
			idx := 0
			for {
				n, err := server.Read(buf)
				if err != nil {
					return
				}
				if n == 0 {
					continue
				}
				pkt := append([]byte(nil), buf[:n]...)
				resp := handler(pkt, idx)
				idx++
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
	return dial
}

func TestBoardTickSTAndSymbols(t *testing.T) {
	cases := []struct {
		symbol string
		market uint8
		board  market.Board
	}{
		{"600519.SH", marketSH, market.BoardMain},
		{"688981.SH", marketSH, market.BoardSTAR},
		{"689009.SH", marketSH, market.BoardSTAR},
		{"000001.SZ", marketSZ, market.BoardMain},
		{"300750.SZ", marketSZ, market.BoardGEM},
		{"301236.SZ", marketSZ, market.BoardGEM},
		{"830799.BJ", marketBJ, market.BoardBSE},
		{"920001.BJ", marketBJ, market.BoardBSE},
	}
	for _, tc := range cases {
		hdr, err := parseSymbol(tc.symbol)
		if err != nil {
			t.Fatalf("parseSymbol(%q): %v", tc.symbol, err)
		}
		if hdr.market != tc.market || hdr.code != tc.symbol[:6] {
			t.Fatalf("parseSymbol(%q) = %+v", tc.symbol, hdr)
		}
		if got := boardFor(hdr.suffix, hdr.code); got != tc.board {
			t.Fatalf("boardFor(%q) = %q, want %q", tc.symbol, got, tc.board)
		}
	}
	for _, bad := range []string{"600519", "600519.sh", "60051A.SH", "600519.HK", "600519.SHX"} {
		if _, err := parseSymbol(bad); !errors.Is(err, ErrInvalidSymbol) {
			t.Fatalf("parseSymbol(%q) err = %v, want ErrInvalidSymbol", bad, err)
		}
	}
	if tickCents(2) != 1 || tickCents(1) != 10 || tickCents(0) != 100 {
		t.Fatalf("unexpected tickCents: %d %d %d", tickCents(2), tickCents(1), tickCents(0))
	}
	if tickCents(3) == 1 {
		t.Fatal("0.001 tick must not look like 0.01 yuan")
	}
	if !isSTName("*ST中安") || !isSTName("ST康美") || isSTName("贵州茅台") {
		t.Fatal("ST name detection mismatch")
	}
	if c, err := rawPriceToCents(1234, 100); err != nil || c != 1234 {
		t.Fatalf("A-share cents = %d, %v", c, err)
	}
	if c, err := rawPriceToCents(1234, 1000); err != nil || c != 123 {
		t.Fatalf("ETF rounded cents = %d, %v", c, err)
	}
}

func TestParseSecurityListGBK(t *testing.T) {
	guizhou := []byte{0xb9, 0xf3, 0xd6, 0xdd, 0xc3, 0xa9, 0xcc, 0xa8} // 贵州茅台
	st := []byte{0x2a, 0x53, 0x54, 0xd6, 0xd0, 0xb0, 0xb2}            // *ST中安
	body := buildListBody(
		listRecordSpec{code: "600519", volunit: 100, nameGBK: guizhou, decimalPoint: 2, preClose: 1500.50},
		listRecordSpec{code: "600654", volunit: 100, nameGBK: st, decimalPoint: 3, preClose: 2.34},
	)
	recs, err := parseSecurityList(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 {
		t.Fatalf("len = %d", len(recs))
	}
	if recs[0].code != "600519" || recs[0].name != "贵州茅台" || recs[0].decimalPoint != 2 {
		t.Fatalf("record 0 = %+v", recs[0])
	}
	if got := int64(math.Round(recs[0].preClose * 100)); got != 150050 {
		t.Fatalf("preClose cents = %d", got)
	}
	if recs[1].name != "*ST中安" || !isSTName(recs[1].name) {
		t.Fatalf("record 1 = %+v", recs[1])
	}
	if _, err := parseSecurityList([]byte{2, 0, 1}); !errors.Is(err, ErrDecode) {
		t.Fatalf("truncated list err = %v", err)
	}
}

func TestQuoteFakeConnection(t *testing.T) {
	fixedNow := time.Date(2026, 12, 30, 16, 30, 0, 0, time.UTC) // 2026-12-31 00:30 Beijing
	quoteResp := responseFrame(buildQuoteBody(marketSH, "600519", 10000, 9900, 9999, 10001))
	suspResp := responseFrame(buildQuoteBody(marketSH, "600519", 0, 9900, 0, 0))
	var calls int
	dial := newFakeDialer(t, func(pkt []byte, reqIndex int) []byte {
		if isHandshakePacket(pkt) {
			return responseFrame(nil)
		}
		if packetKind(pkt) != "quotes" {
			t.Errorf("unexpected packet kind %s", packetKind(pkt))
			return responseFrame(nil)
		}
		calls++
		if calls == 1 {
			return quoteResp
		}
		return suspResp
	})
	c := New(Config{Addresses: []string{"fake:7709"}, Clock: fakeClock{now: fixedNow}, Dialer: dial})
	q, err := c.Quote(context.Background(), "600519.SH")
	if err != nil {
		t.Fatal(err)
	}
	if q.Last != 10000 || q.Bid1 != 9999 || q.Ask1 != 10001 {
		t.Fatalf("quote prices = %+v", q)
	}
	if q.Suspended == nil || *q.Suspended {
		t.Fatalf("suspended = %v", q.Suspended)
	}
	if q.TradeDate != "2026-12-31" {
		t.Fatalf("trade date = %q", q.TradeDate)
	}
	if !q.ObservedAt.Equal(fixedNow) || q.Symbol != "600519.SH" {
		t.Fatalf("observed/symbol = %+v", q)
	}
	q2, err := c.Quote(context.Background(), "600519.SH")
	if err != nil {
		t.Fatal(err)
	}
	if q2.Suspended == nil || !*q2.Suspended || q2.Last != 0 {
		t.Fatalf("suspended quote = %+v", q2)
	}
}

func TestQuoteErrors(t *testing.T) {
	t.Run("missing suspension fields", func(t *testing.T) {
		dial := newFakeDialer(t, func(pkt []byte, _ int) []byte {
			if isHandshakePacket(pkt) {
				return responseFrame(nil)
			}
			return responseFrame(buildQuoteBody(marketSH, "600519", 0, 0, 0, 0))
		})
		c := New(Config{Addresses: []string{"fake:1"}, Dialer: dial})
		_, err := c.Quote(context.Background(), "600519.SH")
		if !errors.Is(err, ErrMissingField) {
			t.Fatalf("err = %v, want ErrMissingField", err)
		}
	})
	t.Run("empty response", func(t *testing.T) {
		dial := newFakeDialer(t, func(pkt []byte, _ int) []byte {
			if isHandshakePacket(pkt) {
				return responseFrame(nil)
			}
			return responseFrame([]byte{0, 0, 0, 0})
		})
		c := New(Config{Addresses: []string{"fake:1"}, Dialer: dial})
		_, err := c.Quote(context.Background(), "600519.SH")
		if !errors.Is(err, ErrEmptyResponse) {
			t.Fatalf("err = %v, want ErrEmptyResponse", err)
		}
	})
	t.Run("wrong code", func(t *testing.T) {
		dial := newFakeDialer(t, func(pkt []byte, _ int) []byte {
			if isHandshakePacket(pkt) {
				return responseFrame(nil)
			}
			return responseFrame(buildQuoteBody(marketSH, "600000", 100, 100, 0, 0))
		})
		c := New(Config{Addresses: []string{"fake:1"}, Dialer: dial})
		_, err := c.Quote(context.Background(), "600519.SH")
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
	})
	t.Run("truncated body", func(t *testing.T) {
		dial := newFakeDialer(t, func(pkt []byte, _ int) []byte {
			if isHandshakePacket(pkt) {
				return responseFrame(nil)
			}
			body := buildQuoteBody(marketSH, "600519", 100, 100, 0, 0)
			return responseFrame(body[:len(body)-3])
		})
		c := New(Config{Addresses: []string{"fake:1"}, Dialer: dial})
		_, err := c.Quote(context.Background(), "600519.SH")
		if !errors.Is(err, ErrDecode) {
			t.Fatalf("err = %v, want ErrDecode", err)
		}
	})
	t.Run("invalid config", func(t *testing.T) {
		c := New(Config{})
		if _, err := c.Quote(context.Background(), "600519.SH"); !errors.Is(err, ErrConfig) {
			t.Fatalf("err = %v, want ErrConfig", err)
		}
	})
}

func TestSecurityInfoPaging(t *testing.T) {
	guizhou := []byte{0xb9, 0xf3, 0xd6, 0xdd, 0xc3, 0xa9, 0xcc, 0xa8}
	st := []byte{0x2a, 0x53, 0x54, 0xd6, 0xd0, 0xb0, 0xb2}
	page0 := buildListBody(listRecordSpec{code: "600000", volunit: 100, nameGBK: st, decimalPoint: 2, preClose: 10})
	page1 := buildListBody(listRecordSpec{code: "600519", volunit: 100, nameGBK: guizhou, decimalPoint: 2, preClose: 1500.5})
	var starts []uint16
	dial := newFakeDialer(t, func(pkt []byte, _ int) []byte {
		if isHandshakePacket(pkt) {
			return responseFrame(nil)
		}
		if packetKind(pkt) != "list" || len(pkt) < 16 {
			t.Errorf("unexpected packet kind %s len %d", packetKind(pkt), len(pkt))
			return responseFrame(nil)
		}
		start := binary.LittleEndian.Uint16(pkt[14:16])
		starts = append(starts, start)
		if start == 0 {
			return responseFrame(page0)
		}
		return responseFrame(page1)
	})
	c := New(Config{Addresses: []string{"fake:1"}, Dialer: dial})
	info, err := c.SecurityInfo(context.Background(), "600519.SH")
	if err != nil {
		t.Fatal(err)
	}
	if info.Symbol != "600519.SH" || info.Board != market.BoardMain || info.TickCents != 1 ||
		info.IsST || info.PreCloseCents != 150050 || info.Name != "贵州茅台" {
		t.Fatalf("info = %+v", info)
	}
	if len(starts) != 2 || starts[0] != 0 || starts[1] != 1 {
		t.Fatalf("list pagination starts = %v", starts)
	}

	// Board and ST/tick variants reuse the same connection and server.
	t.Run("STAR ST and ETF tick", func(t *testing.T) {
		body := buildListBody(listRecordSpec{code: "688001", volunit: 200, nameGBK: st, decimalPoint: 3, preClose: 12.34})
		dial2 := newFakeDialer(t, func(pkt []byte, _ int) []byte {
			if isHandshakePacket(pkt) {
				return responseFrame(nil)
			}
			return responseFrame(body)
		})
		c2 := New(Config{Host: "fake", Port: 7709, Dialer: dial2})
		got, err := c2.SecurityInfo(context.Background(), "688001.SH")
		if err != nil {
			t.Fatal(err)
		}
		if got.Board != market.BoardSTAR || !got.IsST || got.TickCents == 1 || got.PreCloseCents != 1234 {
			t.Fatalf("info = %+v", got)
		}
	})

	t.Run("not found", func(t *testing.T) {
		dial3 := newFakeDialer(t, func(pkt []byte, _ int) []byte {
			if isHandshakePacket(pkt) {
				return responseFrame(nil)
			}
			return responseFrame(page0)
		})
		c3 := New(Config{Addresses: []string{"fake:1"}, Dialer: dial3})
		_, err := c3.SecurityInfo(context.Background(), "600519.SH")
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
	})

	t.Run("missing preclose", func(t *testing.T) {
		body := buildListBody(listRecordSpec{code: "600519", volunit: 100, nameGBK: guizhou, decimalPoint: 2, preClose: 0})
		dial4 := newFakeDialer(t, func(pkt []byte, _ int) []byte {
			if isHandshakePacket(pkt) {
				return responseFrame(nil)
			}
			return responseFrame(body)
		})
		c4 := New(Config{Addresses: []string{"fake:1"}, Dialer: dial4})
		_, err := c4.SecurityInfo(context.Background(), "600519.SH")
		if !errors.Is(err, ErrMissingField) {
			t.Fatalf("err = %v, want ErrMissingField", err)
		}
	})
}

func TestTimeoutAndContext(t *testing.T) {
	t.Run("client timeout", func(t *testing.T) {
		dial := newFakeDialer(t, func(pkt []byte, _ int) []byte {
			if isHandshakePacket(pkt) {
				return responseFrame(nil)
			}
			return nil // never respond
		})
		c := New(Config{Addresses: []string{"fake:1"}, Timeout: 40 * time.Millisecond, Dialer: dial})
		start := time.Now()
		_, err := c.Quote(context.Background(), "600519.SH")
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("err = %v, want ErrTimeout", err)
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("timeout took too long: %v", time.Since(start))
		}
	})
	t.Run("context deadline", func(t *testing.T) {
		dial := newFakeDialer(t, func(pkt []byte, _ int) []byte {
			if isHandshakePacket(pkt) {
				return responseFrame(nil)
			}
			return nil
		})
		c := New(Config{Addresses: []string{"fake:1"}, Timeout: 5 * time.Second, Dialer: dial})
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		_, err := c.Quote(ctx, "600519.SH")
		if !errors.Is(err, ErrTimeout) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want ErrTimeout and context.DeadlineExceeded", err)
		}
	})
	t.Run("canceled before call", func(t *testing.T) {
		c := New(Config{Addresses: []string{"fake:1"}})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := c.Quote(ctx, "600519.SH"); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})
}

func TestCompressedResponseAndDecompressError(t *testing.T) {
	body := buildQuoteBody(marketSH, "600519", 10000, 9900, 9999, 10001)
	dial := newFakeDialer(t, func(pkt []byte, _ int) []byte {
		if isHandshakePacket(pkt) {
			return responseFrame(nil)
		}
		return compressedResponseFrame(t, body)
	})
	c := New(Config{Addresses: []string{"fake:1"}, Dialer: dial})
	q, err := c.Quote(context.Background(), "600519.SH")
	if err != nil {
		t.Fatal(err)
	}
	if q.Last != 10000 {
		t.Fatalf("last = %d", q.Last)
	}

	badDial := newFakeDialer(t, func(pkt []byte, _ int) []byte {
		if isHandshakePacket(pkt) {
			return responseFrame(nil)
		}
		return rawFrame([]byte{1, 2, 3, 4}, 100)
	})
	bad := New(Config{Addresses: []string{"fake:1"}, Dialer: badDial})
	if _, err := bad.Quote(context.Background(), "600519.SH"); !errors.Is(err, ErrDecompress) {
		t.Fatalf("err = %v, want ErrDecompress", err)
	}
}

func TestAddressConfigAndFailover(t *testing.T) {
	cases := []struct {
		raw  string
		port int
		want string
	}{
		{"127.0.0.1:7709", 7709, "127.0.0.1:7709"},
		{"127.0.0.1", 7709, "127.0.0.1:7709"},
		{"tcp://127.0.0.1:8000", 7709, "127.0.0.1:8000"},
		{"tcp://example.com", 7709, "example.com:7709"},
		{"example.com:9000", 0, "example.com:9000"},
	}
	for _, tc := range cases {
		got, err := normalizeAddress(tc.raw, tc.port)
		if err != nil || got != tc.want {
			t.Fatalf("normalizeAddress(%q,%d) = %q, %v; want %q", tc.raw, tc.port, got, err, tc.want)
		}
	}
	for _, bad := range []string{"", "http://example.com:7709", "host:0", "host:99999", "host:abc"} {
		if _, err := normalizeAddress(bad, 7709); err == nil {
			t.Fatalf("normalizeAddress(%q) succeeded", bad)
		}
	}
	// BaseURL mapping (config tdx.base_url -> Config.BaseURL).
	if addrs, err := resolveAddresses(Config{BaseURL: "tcp://10.0.0.1:7709", Timeout: time.Second}); err != nil || len(addrs) != 1 || addrs[0] != "10.0.0.1:7709" {
		t.Fatalf("resolveAddresses base url = %v, %v", addrs, err)
	}

	// First address fails to dial, second succeeds.
	goodDial := newFakeDialer(t, func(pkt []byte, _ int) []byte {
		if isHandshakePacket(pkt) {
			return responseFrame(nil)
		}
		return responseFrame(buildQuoteBody(marketSH, "600519", 10000, 9900, 9999, 10001))
	})
	var mu sync.Mutex
	var tried []string
	dial := dialFunc(func(ctx context.Context, network, addr string) (net.Conn, error) {
		mu.Lock()
		tried = append(tried, addr)
		mu.Unlock()
		if addr == "bad:1" {
			return nil, errors.New("connection refused")
		}
		return goodDial.DialContext(ctx, network, addr)
	})
	c := New(Config{Addresses: []string{"bad:1", "good:2"}, Dialer: dial})
	q, err := c.Quote(context.Background(), "600519.SH")
	if err != nil {
		t.Fatal(err)
	}
	if q.Last != 10000 {
		t.Fatalf("last = %d", q.Last)
	}
	if len(tried) != 2 || tried[0] != "bad:1" || tried[1] != "good:2" {
		t.Fatalf("dial order = %v", tried)
	}
}
