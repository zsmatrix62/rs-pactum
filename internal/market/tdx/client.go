package tdx

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/market"
)

const defaultPort = 7709
const defaultTimeout = 5 * time.Second

// Clock is the injectable time source for observation timestamps.
type Clock interface {
	Now() time.Time
}

// Dialer is the injectable TCP connection factory used by tests or custom transports.
type Dialer interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
}

// HandshakeMode selects which TDX setup commands run after connecting.
type HandshakeMode int

const (
	// HandshakeDefault sends setup commands 1 and 2 (skip command 3).
	HandshakeDefault HandshakeMode = iota
	HandshakeNone
	HandshakeCmd1Only
	HandshakeFull
)

// Config configures a TDX client. Addresses take precedence over BaseURL and Host/Port.
// BaseURL accepts "host:port", "host" (default port 7709), or "tcp://host:port".
// When Store is set, candidates are loaded from the database and availability
// marks are persisted there; Seeds (or config addresses) initialize an empty table.
type Config struct {
	Addresses []string
	BaseURL   string
	Host      string
	Port      int
	Timeout   time.Duration
	Clock     Clock
	Dialer    Dialer
	Handshake HandshakeMode
	Store     EndpointStore
	Seeds     []EndpointSeed
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

type connSlot struct {
	mu     sync.Mutex
	conn   net.Conn
	closed bool
}

type securityInfoCacheEntry struct {
	info      market.SecurityInfo
	expiresAt time.Time
}

// Client is a TDX quote/security-info client implementing market.QuoteSource.
type Client struct {
	addrErr   error
	timeout   time.Duration
	clock     Clock
	dialer    Dialer
	handshake [][]byte
	store     EndpointStore
	seeds     []EndpointSeed

	reloadMu  sync.Mutex
	mu        sync.Mutex
	endpoints []Endpoint
	loaded    bool
	lastLoad  time.Time
	seeded    bool
	reloading bool

	// conns holds per-endpoint slots; each slot's mutex serializes requests on
	// that endpoint without blocking other endpoints.
	conns        map[string]*connSlot
	nextEndpoint int

	infoMu    sync.Mutex
	infoCache map[string]securityInfoCacheEntry
}

// New constructs a TDX client. Invalid configuration is reported on first use.
func New(cfg Config) *Client {
	c := &Client{
		clock:     cfg.Clock,
		timeout:   cfg.Timeout,
		handshake: handshakeCommands(cfg.Handshake),
		store:     cfg.Store,
		conns:     make(map[string]*connSlot),
		infoCache: make(map[string]securityInfoCacheEntry),
	}
	if c.clock == nil {
		c.clock = systemClock{}
	}
	if c.timeout <= 0 {
		c.timeout = defaultTimeout
	}
	if cfg.Dialer != nil {
		c.dialer = cfg.Dialer
	} else {
		c.dialer = &net.Dialer{Timeout: c.timeout, KeepAlive: 30 * time.Second}
	}
	seeds, err := resolveClientSeeds(cfg)
	if err != nil {
		c.addrErr = err
	} else {
		c.seeds = seeds
	}
	if c.store == nil {
		if c.addrErr == nil {
			c.endpoints = endpointsFromSeeds(c.seeds)
			c.loaded = true
			c.lastLoad = c.clock.Now()
		}
	}
	return c
}

func resolveClientSeeds(cfg Config) ([]EndpointSeed, error) {
	if len(cfg.Seeds) > 0 {
		return normalizeSeedList(cfg.Seeds)
	}
	addrs, hasAny, err := resolveConfiguredAddresses(cfg)
	if err != nil {
		return nil, err
	}
	if !hasAny {
		if cfg.Store != nil {
			return nil, nil
		}
		return nil, fmt.Errorf("%w: no address configured (set addresses, base_url, or host)", ErrConfig)
	}
	seeds := make([]EndpointSeed, len(addrs))
	for i, addr := range addrs {
		seeds[i] = EndpointSeed{Address: addr, Priority: i}
	}
	return seeds, nil
}

func normalizeSeedList(in []EndpointSeed) ([]EndpointSeed, error) {
	out := make([]EndpointSeed, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for i, seed := range in {
		addr, err := normalizeAddress(seed.Address, defaultPort)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[addr]; dup {
			continue
		}
		seen[addr] = struct{}{}
		out = append(out, EndpointSeed{Name: seed.Name, Address: addr, Priority: i})
	}
	return out, nil
}

func resolveConfiguredAddresses(cfg Config) ([]string, bool, error) {
	port := cfg.Port
	if port <= 0 {
		port = defaultPort
	}
	if port > 65535 {
		return nil, false, fmt.Errorf("%w: invalid port %d", ErrConfig, port)
	}
	var raw []string
	switch {
	case len(cfg.Addresses) > 0:
		raw = cfg.Addresses
	case strings.TrimSpace(cfg.BaseURL) != "":
		raw = []string{cfg.BaseURL}
	case strings.TrimSpace(cfg.Host) != "":
		if cfg.Port > 0 {
			raw = []string{net.JoinHostPort(strings.Trim(cfg.Host, "[]"), strconv.Itoa(cfg.Port))}
		} else {
			raw = []string{cfg.Host}
		}
	}
	if len(raw) == 0 {
		return nil, false, nil
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, item := range raw {
		addr, err := normalizeAddress(item, port)
		if err != nil {
			return nil, false, err
		}
		if _, dup := seen[addr]; dup {
			continue
		}
		seen[addr] = struct{}{}
		out = append(out, addr)
	}
	return out, true, nil
}

func resolveAddresses(cfg Config) ([]string, error) {
	addrs, hasAny, err := resolveConfiguredAddresses(cfg)
	if err != nil {
		return nil, err
	}
	if !hasAny {
		return nil, fmt.Errorf("%w: no address configured (set addresses, base_url, or host)", ErrConfig)
	}
	return addrs, nil
}

func normalizeAddress(raw string, defaultPort int) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("%w: empty address", ErrConfig)
	}
	if idx := strings.Index(s, "://"); idx >= 0 {
		scheme := strings.ToLower(s[:idx])
		if scheme != "tcp" {
			return "", fmt.Errorf("%w: unsupported scheme %q", ErrConfig, scheme)
		}
		s = s[idx+3:]
	}
	if s == "" || strings.ContainsAny(s, "/?#") {
		return "", fmt.Errorf("%w: invalid address %q", ErrConfig, raw)
	}
	if host, p, err := net.SplitHostPort(s); err == nil {
		if host == "" {
			return "", fmt.Errorf("%w: missing host in %q", ErrConfig, raw)
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return "", fmt.Errorf("%w: invalid port in %q", ErrConfig, raw)
		}
		return net.JoinHostPort(host, p), nil
	}
	if strings.Contains(s, ":") && !strings.HasPrefix(s, "[") {
		return "", fmt.Errorf("%w: invalid address %q", ErrConfig, raw)
	}
	host := strings.Trim(s, "[]")
	if host == "" {
		return "", fmt.Errorf("%w: missing host in %q", ErrConfig, raw)
	}
	return net.JoinHostPort(host, strconv.Itoa(defaultPort)), nil
}

func handshakeCommands(mode HandshakeMode) [][]byte {
	switch mode {
	case HandshakeNone:
		return nil
	case HandshakeCmd1Only:
		return [][]byte{setupCmd1}
	case HandshakeFull:
		return [][]byte{setupCmd1, setupCmd2, setupCmd3}
	default:
		return [][]byte{setupCmd1, setupCmd2}
	}
}

func (c *Client) ready() error {
	if c.addrErr != nil {
		return c.addrErr
	}
	c.mu.Lock()
	empty := c.store == nil && len(c.endpoints) == 0 && len(c.seeds) == 0
	c.mu.Unlock()
	if empty {
		return fmt.Errorf("%w: no address configured", ErrConfig)
	}
	return nil
}

// Quote fetches a single security's real-time quote.
func (c *Client) Quote(ctx context.Context, symbol string) (market.Quote, error) {
	if err := c.ready(); err != nil {
		return market.Quote{}, err
	}
	hdr, err := parseSymbol(symbol)
	if err != nil {
		return market.Quote{}, err
	}
	body, err := c.exchange(ctx, buildSecurityQuotesPacket(hdr.market, hdr.code), false)
	if err != nil {
		return market.Quote{}, err
	}
	recs, err := parseSecurityQuotes(body)
	if err != nil {
		return market.Quote{}, err
	}
	var rec *rawQuote
	for i := range recs {
		if recs[i].market == hdr.market && recs[i].code == hdr.code {
			rec = &recs[i]
			break
		}
	}
	if rec == nil {
		if len(recs) == 0 {
			return market.Quote{}, fmt.Errorf("%w: quote response for %s is empty", ErrEmptyResponse, symbol)
		}
		return market.Quote{}, fmt.Errorf("%w: quote for %s missing from response", ErrNotFound, symbol)
	}
	if rec.priceRaw < 0 {
		return market.Quote{}, fmt.Errorf("%w: negative last price for %s", ErrDecode, symbol)
	}
	suspended := false
	switch {
	case rec.priceRaw > 0:
		suspended = false
	case rec.lastCloseRaw > 0:
		suspended = true
	default:
		return market.Quote{}, fmt.Errorf("%w: %s has no last price or previous close; cannot determine suspension", ErrMissingField, symbol)
	}
	scale := securityScale(hdr.market, hdr.code)
	last, err := rawPriceToCents(rec.priceRaw, scale)
	if err != nil {
		return market.Quote{}, err
	}
	ask1, err := rawPriceToCents(rec.ask1Raw, scale)
	if err != nil {
		return market.Quote{}, err
	}
	bid1, err := rawPriceToCents(rec.bid1Raw, scale)
	if err != nil {
		return market.Quote{}, err
	}
	if ask1 < 0 || bid1 < 0 {
		return market.Quote{}, fmt.Errorf("%w: negative bid/ask for %s", ErrDecode, symbol)
	}
	now := c.clock.Now()
	return market.Quote{
		Symbol:     symbol,
		TradeDate:  market.BeijingDate(now),
		Last:       last,
		Ask1:       ask1,
		Bid1:       bid1,
		Suspended:  &suspended,
		ObservedAt: now,
	}, nil
}

// SecurityInfo fetches static security metadata (board/tick/ST/pre-close/name).
func (c *Client) SecurityInfo(ctx context.Context, symbol string) (market.SecurityInfo, error) {
	if err := c.ready(); err != nil {
		return market.SecurityInfo{}, err
	}
	hdr, err := parseSymbol(symbol)
	if err != nil {
		return market.SecurityInfo{}, err
	}
	if cached, ok := c.cachedSecurityInfo(symbol); ok {
		return cached, nil
	}
	rec, err := c.findSecurity(ctx, hdr.market, hdr.code)
	if err != nil {
		return market.SecurityInfo{}, err
	}
	if rec.name == "" {
		return market.SecurityInfo{}, fmt.Errorf("%w: security %s name is empty", ErrMissingField, symbol)
	}
	preClose := math.Round(rec.preClose * 100)
	if math.IsNaN(preClose) || math.IsInf(preClose, 0) || preClose <= 0 || preClose > math.MaxInt64 {
		return market.SecurityInfo{}, fmt.Errorf("%w: security %s has invalid previous close", ErrMissingField, symbol)
	}
	info := market.SecurityInfo{
		Symbol:        symbol,
		Board:         boardFor(hdr.suffix, hdr.code),
		TickCents:     tickCents(rec.decimalPoint),
		IsST:          isSTName(rec.name),
		PreCloseCents: int64(preClose),
		Name:          rec.name,
	}
	c.cacheSecurityInfo(symbol, info)
	return info, nil
}

func (c *Client) cachedSecurityInfo(symbol string) (market.SecurityInfo, bool) {
	now := c.clock.Now()
	c.infoMu.Lock()
	defer c.infoMu.Unlock()
	entry, ok := c.infoCache[symbol]
	if !ok {
		return market.SecurityInfo{}, false
	}
	if !now.Before(entry.expiresAt) {
		delete(c.infoCache, symbol)
		return market.SecurityInfo{}, false
	}
	return entry.info, true
}

func (c *Client) cacheSecurityInfo(symbol string, info market.SecurityInfo) {
	now := c.clock.Now()
	c.infoMu.Lock()
	defer c.infoMu.Unlock()
	if c.infoCache == nil {
		c.infoCache = make(map[string]securityInfoCacheEntry)
	}
	if len(c.infoCache) >= securityInfoCacheMax {
		for key, entry := range c.infoCache {
			if !now.Before(entry.expiresAt) {
				delete(c.infoCache, key)
			}
		}
		for key := range c.infoCache {
			if len(c.infoCache) < securityInfoCacheMax {
				break
			}
			delete(c.infoCache, key)
		}
	}
	c.infoCache[symbol] = securityInfoCacheEntry{info: info, expiresAt: now.Add(securityInfoCacheTTL)}
}

func (c *Client) findSecurity(ctx context.Context, mk uint8, code string) (rawSecurity, error) {
	var start uint16
	var prevSig string
	for pages := 0; pages < 64; pages++ {
		body, err := c.exchange(ctx, buildSecurityListPacket(mk, start), false)
		if err != nil {
			return rawSecurity{}, err
		}
		recs, err := parseSecurityList(body)
		if err != nil {
			return rawSecurity{}, err
		}
		for _, rec := range recs {
			if rec.code == code {
				return rec, nil
			}
		}
		if len(recs) == 0 {
			break
		}
		sig := fmt.Sprintf("%s:%s:%d", recs[0].code, recs[len(recs)-1].code, len(recs))
		if pages > 0 && sig == prevSig {
			break
		}
		prevSig = sig
		next := int(start) + len(recs)
		if next > math.MaxUint16 {
			break
		}
		start = uint16(next)
	}
	return rawSecurity{}, fmt.Errorf("%w: security code %s not found in market %d list", ErrNotFound, code, mk)
}

type symbolHeader struct {
	market uint8
	suffix string
	code   string
}

func parseSymbol(symbol string) (symbolHeader, error) {
	if len(symbol) != 9 || symbol[6] != '.' {
		return symbolHeader{}, fmt.Errorf("%w: %q must look like 600519.SH", ErrInvalidSymbol, symbol)
	}
	code := symbol[:6]
	for i := 0; i < len(code); i++ {
		if code[i] < '0' || code[i] > '9' {
			return symbolHeader{}, fmt.Errorf("%w: %q has non-digit code", ErrInvalidSymbol, symbol)
		}
	}
	suffix := symbol[7:]
	switch suffix {
	case "SH":
		return symbolHeader{market: marketSH, suffix: suffix, code: code}, nil
	case "SZ":
		return symbolHeader{market: marketSZ, suffix: suffix, code: code}, nil
	case "BJ":
		return symbolHeader{market: marketBJ, suffix: suffix, code: code}, nil
	default:
		return symbolHeader{}, fmt.Errorf("%w: %q has unsupported exchange suffix", ErrInvalidSymbol, symbol)
	}
}

func boardFor(suffix, code string) market.Board {
	switch suffix {
	case "BJ":
		return market.BoardBSE
	case "SH":
		if strings.HasPrefix(code, "688") || strings.HasPrefix(code, "689") {
			return market.BoardSTAR
		}
		return market.BoardMain
	case "SZ":
		if strings.HasPrefix(code, "300") || strings.HasPrefix(code, "301") {
			return market.BoardGEM
		}
		return market.BoardMain
	default:
		return market.BoardMain
	}
}

func tickCents(decimalPoint uint8) int64 {
	switch decimalPoint {
	case 0:
		return 100
	case 1:
		return 10
	case 2:
		return 1
	default:
		// Finer than 0.01 yuan (e.g. 0.001 for ETFs); not representable in integer
		// cents, returned as 0 so pricing rejects with UNSUPPORTED_TICK_SIZE.
		return 0
	}
}

func isSTName(name string) bool {
	return strings.Contains(strings.ToUpper(name), "ST")
}

func rawPriceToCents(raw, scale int64) (int64, error) {
	if scale <= 0 {
		return 0, fmt.Errorf("%w: invalid price scale %d", ErrDecode, scale)
	}
	if scale == 100 {
		return raw, nil
	}
	if raw > math.MaxInt64/100 || raw < math.MinInt64/100 {
		return 0, fmt.Errorf("%w: price overflow", ErrDecode)
	}
	n := raw * 100
	if n >= 0 {
		return (n + scale/2) / scale, nil
	}
	return -((-n + scale/2) / scale), nil
}

func (c *Client) exchange(ctx context.Context, packet []byte, allowEmpty bool) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, ctxError(err)
	}
	if err := c.reloadEndpoints(ctx, false); err != nil {
		return nil, err
	}
	addrs := c.selectCandidateAddrs(c.clock.Now())
	if len(addrs) == 0 {
		return nil, fmt.Errorf("%w: no tdx server available", ErrDial)
	}
	exchangeCtx, cancel := context.WithTimeout(ctx, time.Duration(exchangeBudgetMultiplier)*c.timeout)
	defer cancel()
	var lastErr error
	for i, addr := range addrs {
		if ctx.Err() != nil {
			return nil, ctxError(ctx.Err())
		}
		if exchangeCtx.Err() != nil {
			break
		}
		if i > 0 {
			c.advanceCursor(addr)
		}
		attemptStart := time.Now()
		attemptCtx, cancelAttempt := context.WithTimeout(exchangeCtx, c.timeout)
		body, err := c.tryEndpoint(attemptCtx, addr, packet, allowEmpty)
		cancelAttempt()
		if err == nil {
			c.markSuccess(ctx, addr, elapsedMS(attemptStart), c.clock.Now())
			return body, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, ctxError(ctx.Err())
		}
		c.markFailure(ctx, addr, err, c.clock.Now())
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("%w: no tdx server available", ErrDial)
	}
	if exErr := exchangeCtx.Err(); exErr != nil && ctx.Err() == nil {
		return nil, ctxError(exErr)
	}
	return nil, lastErr
}

func (c *Client) slotFor(addr string) *connSlot {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conns == nil {
		c.conns = make(map[string]*connSlot)
	}
	slot := c.conns[addr]
	if slot == nil {
		slot = &connSlot{}
		c.conns[addr] = slot
	}
	return slot
}

func (c *Client) tryEndpoint(ctx context.Context, addr string, packet []byte, allowEmpty bool) ([]byte, error) {
	slot := c.slotFor(addr)
	slot.mu.Lock()
	defer slot.mu.Unlock()
	if slot.closed {
		return nil, fmt.Errorf("%w: endpoint %s connection slot closed", ErrDisconnected, addr)
	}
	if slot.conn != nil {
		body, err := c.roundTrip(ctx, slot.conn, packet, allowEmpty)
		if err == nil {
			return body, nil
		}
		_ = slot.conn.Close()
		slot.conn = nil
		if isFramingError(err) || errors.Is(err, ErrTimeout) {
			return nil, err
		}
		if ctx.Err() != nil {
			return nil, ctxError(ctx.Err())
		}
	}
	conn, err := c.dial(ctx, addr)
	if err != nil {
		return nil, err
	}
	body, err := c.roundTrip(ctx, conn, packet, allowEmpty)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	slot.conn = conn
	return body, nil
}

func (c *Client) selectCandidateAddrs(now time.Time) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(c.endpoints)
	if n == 0 {
		return nil
	}
	start := c.nextEndpoint % n
	if start < 0 {
		start = 0
	}
	usable := make([]int, 0, n)
	enabled := make([]int, 0, n)
	for i := 0; i < n; i++ {
		idx := (start + i) % n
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
	chosen := usable
	if len(chosen) == 0 {
		chosen = enabled
	}
	addrs := make([]string, 0, len(chosen))
	for _, idx := range chosen {
		addrs = append(addrs, c.endpoints[idx].Address)
	}
	if len(chosen) > 0 {
		c.nextEndpoint = (chosen[0] + 1) % n
	}
	return addrs
}

func (c *Client) advanceCursor(addr string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(c.endpoints)
	for i := range c.endpoints {
		if c.endpoints[i].Address == addr {
			c.nextEndpoint = (i + 1) % n
			return
		}
	}
}

// Close closes all active server connections.
func (c *Client) Close() error {
	c.mu.Lock()
	slots := make([]*connSlot, 0, len(c.conns))
	for addr, slot := range c.conns {
		slots = append(slots, slot)
		delete(c.conns, addr)
	}
	c.mu.Unlock()
	var firstErr error
	for _, slot := range slots {
		slot.mu.Lock()
		slot.closed = true
		if slot.conn != nil {
			if err := slot.conn.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
			slot.conn = nil
		}
		slot.mu.Unlock()
	}
	return firstErr
}

func (c *Client) dial(ctx context.Context, addr string) (net.Conn, error) {
	conn, err := c.dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctxError(ctx.Err())
		}
		return nil, fmt.Errorf("%w: %s: %w", ErrDial, addr, err)
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	for _, cmd := range c.handshake {
		if _, err := c.roundTrip(ctx, conn, cmd, true); err != nil {
			_ = conn.Close()
			return nil, err
		}
	}
	return conn, nil
}

func (c *Client) roundTrip(ctx context.Context, conn net.Conn, packet []byte, allowEmpty bool) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, ctxError(err)
	}
	deadline := time.Now().Add(c.timeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, fmt.Errorf("%w: set deadline: %v", ErrDisconnected, err)
	}
	fired := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
		close(fired)
	})
	defer func() {
		if !stop() {
			<-fired
		}
	}()

	if err := writeFull(conn, packet); err != nil {
		return nil, mapNetError(ctx, "write request", err)
	}
	header := make([]byte, responseHeaderSize)
	if _, err := io.ReadFull(conn, header); err != nil {
		return nil, mapNetError(ctx, "read response header", err)
	}
	zipSize := int(binary.LittleEndian.Uint16(header[12:14]))
	unzipSize := int(binary.LittleEndian.Uint16(header[14:16]))
	if unzipSize > maxFrameBytes {
		return nil, fmt.Errorf("%w: response frame too large: %d", ErrDecode, unzipSize)
	}
	body := make([]byte, zipSize)
	if zipSize > 0 {
		if _, err := io.ReadFull(conn, body); err != nil {
			return nil, mapNetError(ctx, "read response body", err)
		}
	}
	if len(body) == 0 && !allowEmpty {
		return nil, ErrEmptyResponse
	}
	if zipSize != unzipSize {
		out, err := decompress(body)
		if err != nil {
			return nil, err
		}
		body = out
	}
	return body, nil
}

func writeFull(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n, err := w.Write(b)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		b = b[n:]
	}
	return nil
}

func isFramingError(err error) bool {
	return errors.Is(err, ErrDecode) || errors.Is(err, ErrDecompress) || errors.Is(err, ErrEmptyResponse)
}

func ctxError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", ErrTimeout, err)
	}
	return err
}

func mapNetError(ctx context.Context, op string, err error) error {
	if ctx.Err() != nil {
		return ctxError(ctx.Err())
	}
	if dl, ok := ctx.Deadline(); ok && !time.Now().Before(dl) {
		return ctxError(context.DeadlineExceeded)
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return fmt.Errorf("%w: %s", ErrTimeout, op)
	}
	return fmt.Errorf("%w: %s: %v", ErrDisconnected, op, err)
}

var _ market.QuoteSource = (*Client)(nil)
