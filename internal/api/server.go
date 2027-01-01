package api

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/account"
	"github.com/zsmatrix62/rs-pactum/internal/clock"
	"github.com/zsmatrix62/rs-pactum/internal/config"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/engine"
	"github.com/zsmatrix62/rs-pactum/internal/portfolio"
	"github.com/zsmatrix62/rs-pactum/internal/store"
)

type routeMatch struct {
	name   string
	params map[string]string
	allow  []string
}

type routeSpec struct {
	name      string
	segments  []string // literal or {param}
	methods   map[string]bool
	needsJSON bool
}

var routes = []routeSpec{
	{name: "healthz", segments: []string{"healthz"}, methods: map[string]bool{"GET": true}},
	{name: "readyz", segments: []string{"readyz"}, methods: map[string]bool{"GET": true}},
	{name: "account_create", segments: []string{"v1", "accounts"}, methods: map[string]bool{"POST": true}, needsJSON: true},
	{name: "account_get", segments: []string{"v1", "accounts", "{account_key}"}, methods: map[string]bool{"GET": true}},
	{name: "account_snapshot", segments: []string{"v1", "accounts", "{account_key}", "snapshot"}, methods: map[string]bool{"GET": true}},
	{name: "account_orders", segments: []string{"v1", "accounts", "{account_key}", "orders"}, methods: map[string]bool{"GET": true}},
	{name: "account_trades", segments: []string{"v1", "accounts", "{account_key}", "trades"}, methods: map[string]bool{"GET": true}},
	{name: "account_stats", segments: []string{"v1", "accounts", "{account_key}", "stats"}, methods: map[string]bool{"GET": true}},
	{name: "contract_create", segments: []string{"v1", "contracts"}, methods: map[string]bool{"POST": true}, needsJSON: true},
	{name: "contract_list", segments: []string{"v1", "contracts"}, methods: map[string]bool{"GET": true}},
	{name: "contract_get", segments: []string{"v1", "contracts", "{contract_id}"}, methods: map[string]bool{"GET": true}},
	{name: "contract_orders", segments: []string{"v1", "contracts", "{contract_id}", "orders"}, methods: map[string]bool{"GET": true}},
	{name: "signal_send", segments: []string{"v1", "contracts", "{contract_id}", "signals"}, methods: map[string]bool{"POST": true}, needsJSON: true},
	{name: "contract_pause", segments: []string{"v1", "contracts", "{contract_id}", "pause"}, methods: map[string]bool{"POST": true}},
	{name: "contract_resume", segments: []string{"v1", "contracts", "{contract_id}", "resume"}, methods: map[string]bool{"POST": true}},
	{name: "contract_terminate", segments: []string{"v1", "contracts", "{contract_id}", "terminate"}, methods: map[string]bool{"POST": true}},
	{name: "events_list", segments: []string{"v1", "events"}, methods: map[string]bool{"GET": true}},
}

type Server struct {
	cfg        config.Config
	engine     *engine.Engine
	acct       *account.Service
	pf         *portfolio.Service
	st         *store.Store
	clk        clock.Clock
	log        *slog.Logger
	limiter    *RateLimiter
	proxies    trustedProxyConfig
	httpSrv    *http.Server
	mu         sync.Mutex
	dbOK       atomic.Bool
	activeMu   sync.Mutex
	active     int
	activeZero chan struct{}
}

func NewServer(cfg config.Config, eng *engine.Engine, acct *account.Service, st *store.Store, clk clock.Clock, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	if clk == nil {
		clk = clock.System()
	}
	s := &Server{cfg: cfg, engine: eng, acct: acct, pf: portfolio.NewService(st, acct, clk, logger), st: st, clk: clk, log: logger,
		limiter: NewRateLimiter(cfg.HTTP.RateLimit.TableCapacity, cfg.HTTP.RateLimit.TableIdleTTL.D(), clk),
		proxies: newTrustedProxies(cfg.HTTP.TrustedProxies)}
	s.dbOK.Store(true)
	return s
}

// StartHealth monitors database health in the background for /readyz (cached; no per-request ping).
func (s *Server) StartHealth(ctx context.Context) {
	go func() {
		defer func() {
			if v := recover(); v != nil {
				s.log.Error("health monitor panic recovered", "panic_type", fmt.Sprintf("%T", v))
				s.dbOK.Store(false)
			}
		}()
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
				err := s.st.DB().PingContext(pingCtx)
				cancel()
				s.dbOK.Store(err == nil)
			}
		}
	}()
}

func (s *Server) Handler() http.Handler { return http.HandlerFunc(s.serveHTTP) }

func (s *Server) beginRequest() {
	s.activeMu.Lock()
	if s.active == 0 {
		s.activeZero = make(chan struct{})
	}
	s.active++
	s.activeMu.Unlock()
}

func (s *Server) endRequest() {
	s.activeMu.Lock()
	s.active--
	if s.active == 0 && s.activeZero != nil {
		close(s.activeZero)
	}
	s.activeMu.Unlock()
}

// Wait blocks until all in-flight HTTP handlers finish or ctx is done.
func (s *Server) Wait(ctx context.Context) error {
	for {
		s.activeMu.Lock()
		if s.active == 0 {
			s.activeMu.Unlock()
			return nil
		}
		ch := s.activeZero
		s.activeMu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

type reqInfo struct {
	id       string
	callerID string
}

type reqInfoKey struct{}

type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(b)
	r.bytes += n
	return n, err
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	s.beginRequest()
	defer s.endRequest()
	start := time.Now()
	info := &reqInfo{id: randomRequestID()}
	ctx := context.WithValue(r.Context(), reqInfoKey{}, info)
	r = r.WithContext(ctx)
	rec := &statusRecorder{ResponseWriter: w}
	w.Header().Set("X-Request-ID", info.id)
	defer func() {
		if p := recover(); p != nil {
			// Log only panic type and stack/request id; never panic value/body/headers.
			s.log.Error("panic recovered", "request_id", info.id, "panic_type", panicType(p), "stack", stackTrace())
			if rec.status == 0 {
				ae := newAPIError(http.StatusInternalServerError, "INTERNAL_ERROR", "internal error")
				writeError(rec, r, s.log, ae)
			}
		}
		if rec.status == 0 {
			rec.status = http.StatusOK
		}
		s.log.Info("http request", "request_id", info.id, "method", r.Method, "path", r.URL.Path, "status", rec.status, "duration_ms", time.Since(start).Milliseconds(), "caller_id", info.callerID)
	}()

	match := matchRoute(r.Method, r.URL.Path)
	if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
		if r.Method != http.MethodGet {
			rec.Header().Set("Allow", "GET")
			writeError(rec, r, s.log, newAPIError(http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "method not allowed"))
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/")
		s.handleHealth(rec, r, name)
		return
	}
	// Route-level timeout applies from here on, including authentication DB lookups.
	timeout := s.cfg.HTTP.RouteTimeouts.Default.D()
	if match != nil && match.name == "account_create" {
		timeout = s.cfg.HTTP.RouteTimeouts.Login.D()
	} else if match != nil && match.name == "signal_send" {
		timeout = s.cfg.HTTP.RouteTimeouts.Signal.D()
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
		r = r.WithContext(ctx)
	}
	if match != nil && match.name == "" {
		// Path exists with other methods; auth still runs first unless path is outside /v1.
		if !strings.HasPrefix(r.URL.Path, "/v1/") {
			writeError(rec, r, s.log, newAPIError(http.StatusNotFound, "NOT_FOUND", "not found"))
			return
		}
	} else if match == nil {
		if !strings.HasPrefix(r.URL.Path, "/v1/") {
			writeError(rec, r, s.log, newAPIError(http.StatusNotFound, "NOT_FOUND", "not found"))
			return
		}
	}
	// IP pre-limit (health excluded).
	if s.cfg.HTTP.RateLimit.IPPerMinute > 0 && s.cfg.HTTP.RateLimit.IPBurst > 0 {
		ip := s.proxies.clientIP(r)
		if ok, retry := s.limiter.Allow("ip:"+ip, s.cfg.HTTP.RateLimit.IPPerMinute, s.cfg.HTTP.RateLimit.IPBurst); !ok {
			s.writeRateLimit(rec, r, retry)
			return
		}
	}
	// Auth.
	callerID, err := s.authenticate(r)
	if err != nil {
		writeError(rec, r, s.log, err)
		return
	}
	info.callerID = string(callerID)
	r = r.WithContext(context.WithValue(r.Context(), callerIDKey{}, callerID))
	if match == nil {
		writeError(rec, r, s.log, newAPIError(http.StatusNotFound, "NOT_FOUND", "not found"))
		return
	}
	if match.name == "" {
		rec.Header().Set("Allow", strings.Join(match.allow, ", "))
		writeError(rec, r, s.log, newAPIError(http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "method not allowed"))
		return
	}
	// Caller rate limit by route class.
	perMin, burst, keyClass := s.cfg.HTTP.RateLimit.CallerPerMinute, s.cfg.HTTP.RateLimit.CallerBurst, "default"
	if match.name == "events_list" {
		perMin, burst, keyClass = s.cfg.HTTP.RateLimit.EventsPerMinute, s.cfg.HTTP.RateLimit.EventsBurst, "events"
	} else if match.name == "account_create" {
		perMin, burst, keyClass = s.cfg.HTTP.RateLimit.LoginPerMinute, s.cfg.HTTP.RateLimit.LoginBurst, "login"
	}
	if keyClass != "default" {
		if ok, retry := s.limiter.Allow(keyClass+":"+string(callerID), perMin, burst); !ok {
			s.writeRateLimit(rec, r, retry)
			return
		}
	} else if ok, retry := s.limiter.Allow("default:"+string(callerID), perMin, burst); !ok {
		s.writeRateLimit(rec, r, retry)
		return
	}
	// Content-Type and body limit for routes that require JSON body.
	route := routeByName(match.name)
	if route.needsJSON {
		ct := r.Header.Get("Content-Type")
		if !isJSONContentType(ct) {
			writeError(rec, r, s.log, newAPIError(http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE", "unsupported media type"))
			return
		}
	}
	r.Body = http.MaxBytesReader(rec, r.Body, s.cfg.HTTP.Limits.BodyBytes)
	if err := s.dispatch(rec, r, match); err != nil {
		if errors.Is(r.Context().Err(), context.DeadlineExceeded) {
			err = context.DeadlineExceeded
		}
		writeError(rec, r, s.log, err)
	}
}

func routeByName(name string) routeSpec {
	for _, rt := range routes {
		if rt.name == name {
			return rt
		}
	}
	return routeSpec{}
}

func matchRoute(method, path string) *routeMatch {
	segs := splitPath(path)
	var selected *routeMatch
	allowSet := map[string]bool{}
	var params map[string]string
	for _, rt := range routes {
		if len(rt.segments) != len(segs) {
			continue
		}
		p := map[string]string{}
		ok := true
		for i, pat := range rt.segments {
			if strings.HasPrefix(pat, "{") && strings.HasSuffix(pat, "}") {
				if segs[i] == "" {
					ok = false
					break
				}
				p[strings.TrimSuffix(strings.TrimPrefix(pat, "{"), "}")] = segs[i]
			} else if pat != segs[i] {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		for m := range rt.methods {
			allowSet[m] = true
		}
		if params == nil {
			params = p
		}
		if rt.methods[method] && selected == nil {
			selected = &routeMatch{name: rt.name, params: p}
		}
	}
	if selected != nil {
		for m := range allowSet {
			selected.allow = append(selected.allow, m)
		}
		sort.Strings(selected.allow)
		return selected
	}
	if len(allowSet) == 0 {
		return nil
	}
	var allow []string
	for m := range allowSet {
		allow = append(allow, m)
	}
	sort.Strings(allow)
	return &routeMatch{name: "", params: params, allow: allow}
}

func splitPath(path string) []string {
	p := strings.TrimPrefix(path, "/")
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

func isJSONContentType(ct string) bool {
	ct = strings.ToLower(strings.TrimSpace(ct))
	if ct == "application/json" {
		return true
	}
	return strings.HasPrefix(ct, "application/json;")
}

func (s *Server) authenticate(r *http.Request) (contract.CallerID, error) {
	h := r.Header.Get("Authorization")
	if h == "" {
		return "", newAPIError(http.StatusUnauthorized, "UNAUTHENTICATED", "unauthenticated")
	}
	parts := strings.SplitN(h, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || parts[1] == "" || strings.Contains(parts[1], " ") {
		return "", newAPIError(http.StatusUnauthorized, "UNAUTHENTICATED", "unauthenticated")
	}
	hash := sha256.Sum256([]byte(parts[1]))
	caller, err := s.st.CallerByAPIKeyHash(r.Context(), hash)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(r.Context().Err(), context.DeadlineExceeded) {
			return "", context.DeadlineExceeded
		}
		if errors.Is(err, store.ErrNotFound) {
			return "", newAPIError(http.StatusUnauthorized, "UNAUTHENTICATED", "unauthenticated")
		}
		return "", &APIError{Status: http.StatusInternalServerError, Code: "INTERNAL_ERROR", Message: "internal error", Internal: err}
	}
	if subtle.ConstantTimeCompare(caller.APIKeyHash[:], hash[:]) != 1 {
		return "", newAPIError(http.StatusUnauthorized, "UNAUTHENTICATED", "unauthenticated")
	}
	return caller.CallerID, nil
}

func callerIDFrom(r *http.Request) contract.CallerID {
	if v, ok := r.Context().Value(callerIDKey{}).(contract.CallerID); ok {
		return v
	}
	return ""
}

func (s *Server) writeRateLimit(w http.ResponseWriter, r *http.Request, retry time.Duration) {
	ae := &APIError{Status: http.StatusTooManyRequests, Code: "RATE_LIMITED", Message: "rate limited", RetryAfter: retry}
	writeError(w, r, s.log, ae)
}

func (s *Server) dispatch(w http.ResponseWriter, r *http.Request, match *routeMatch) error {
	switch match.name {
	case "account_create":
		return s.handleCreateAccount(w, r)
	case "account_get":
		return s.handleGetAccount(w, r, match.params["account_key"])
	case "account_snapshot":
		return s.handleAccountSnapshot(w, r, match.params["account_key"])
	case "account_orders":
		return s.handleAccountOrders(w, r, match.params["account_key"])
	case "account_trades":
		return s.handleAccountTrades(w, r, match.params["account_key"])
	case "account_stats":
		return s.handleAccountStats(w, r, match.params["account_key"])
	case "contract_create":
		return s.handleCreateContract(w, r)
	case "contract_list":
		return s.handleListContracts(w, r)
	case "contract_get":
		return s.handleGetContract(w, r, match.params["contract_id"])
	case "contract_orders":
		return s.handleListOrders(w, r, match.params["contract_id"])
	case "signal_send":
		return s.handleSendSignal(w, r, match.params["contract_id"])
	case "contract_pause", "contract_resume", "contract_terminate":
		return s.handleControl(w, r, match.params["contract_id"], match.name)
	case "events_list":
		return s.handleEvents(w, r)
	default:
		return newAPIError(http.StatusNotFound, "NOT_FOUND", "not found")
	}
}

func writeJSON[T any](w http.ResponseWriter, status int, v T) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func readBody(r *http.Request) ([]byte, error) {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return nil, newAPIError(http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "payload too large")
		}
		return nil, err
	}
	return b, nil
}
