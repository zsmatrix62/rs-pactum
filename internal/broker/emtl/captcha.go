package emtl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// CaptchaSolver recognizes an EMTL captcha image.
type CaptchaSolver interface {
	Solve(ctx context.Context, image []byte) (string, error)
}

var (
	// ErrTransient marks a solver infrastructure failure (network, timeout,
	// protocol, circuit open, queue full).
	ErrTransient = errors.New("emtl: captcha solver transient failure")
	// ErrUnavailable marks an unconfigured/unavailable solver.
	ErrUnavailable = errors.New("emtl: captcha solver unavailable")
)

// FixedCodeSolver always returns the configured code. It is for tests and
// fixed-fake sites only.
type FixedCodeSolver struct {
	Code string
}

func NewFixedCodeSolver(code string) *FixedCodeSolver {
	return &FixedCodeSolver{Code: code}
}

func (s FixedCodeSolver) Solve(_ context.Context, _ []byte) (string, error) {
	return s.Code, nil
}

// UnavailableSolver is the default solver when OCR is not configured.
type UnavailableSolver struct{}

func (UnavailableSolver) Solve(_ context.Context, _ []byte) (string, error) {
	return "", ErrUnavailable
}

const (
	maxCaptchaImageBytes = 1 << 20
	maxCaptchaDimension  = 2000
)

var pngMagic = []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}
var jpegMagic = []byte{0xff, 0xd8, 0xff}

// ValidateCaptchaImage validates size, PNG/JPEG magic and decoded dimensions.
func ValidateCaptchaImage(data []byte) error {
	if len(data) == 0 {
		return errors.New("empty captcha image")
	}
	if len(data) > maxCaptchaImageBytes {
		return errors.New("captcha image exceeds 1 MiB")
	}
	isPNG := bytes.HasPrefix(data, pngMagic)
	isJPEG := bytes.HasPrefix(data, jpegMagic)
	if !isPNG && !isJPEG {
		return errors.New("captcha image is not PNG or JPEG")
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("invalid captcha image: %v", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxCaptchaDimension || cfg.Height > maxCaptchaDimension {
		return errors.New("captcha image dimensions out of range")
	}
	return nil
}

func validCaptchaCode(code string) bool {
	if len(code) < 4 || len(code) > 6 {
		return false
	}
	for i := 0; i < len(code); i++ {
		c := code[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			return false
		}
	}
	return true
}

// SidecarConfig configures the OCR sidecar HTTP client.
type SidecarConfig struct {
	Socket       string
	URL          string
	Token        string
	Timeout      time.Duration
	HTTPClient   *http.Client
	MaxInflight  int
	QueueSize    int
	OpenDuration time.Duration
	Now          func() time.Time
}

type breakerState int

const (
	breakerClosed breakerState = iota
	breakerOpen
	breakerHalfOpen
)

type breakerSample struct {
	at time.Time
	ok bool
}

// SidecarSolver is a lightweight client for the pactum OCR sidecar protocol.
// It supports Unix sockets and HTTP(S), applies a per-request timeout, counts
// consecutive invalid outputs and has a process-local circuit breaker.
type SidecarSolver struct {
	baseURL      string
	token        string
	timeout      time.Duration
	client       *http.Client
	configErr    error
	now          func() time.Time
	openDuration time.Duration

	sem       chan struct{}
	queueMu   sync.Mutex
	waiting   int
	queueSize int

	mu                  sync.Mutex
	state               breakerState
	openUntil           time.Time
	probeInFlight       bool
	consecutiveFailures int
	samples             []breakerSample
	consecutiveInvalid  int
}

func validateUnixSocket(socket string) error {
	if socket == "" {
		return fmt.Errorf("%w: empty unix socket", ErrUnavailable)
	}
	dirInfo, err := os.Stat(filepath.Dir(socket))
	if err != nil {
		return fmt.Errorf("%w: stat socket dir: %v", ErrTransient, err)
	}
	if !dirInfo.IsDir() || dirInfo.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%w: insecure socket directory permissions", ErrUnavailable)
	}
	info, err := os.Lstat(socket)
	if err != nil {
		return fmt.Errorf("%w: stat socket: %v", ErrTransient, err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%w: path is not a unix socket", ErrUnavailable)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%w: unix socket permissions must be <=0600", ErrUnavailable)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("%w: unix socket owner mismatch", ErrUnavailable)
	}
	return nil
}

func NewSidecarSolver(cfg SidecarConfig) *SidecarSolver {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	openDuration := cfg.OpenDuration
	if openDuration <= 0 {
		openDuration = 30 * time.Second
	}
	maxInflight := cfg.MaxInflight
	if maxInflight <= 0 {
		maxInflight = 2
	}
	if maxInflight > 4 {
		maxInflight = 4
	}
	queueSize := cfg.QueueSize
	if queueSize <= 0 {
		queueSize = 8
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	s := &SidecarSolver{
		token:        cfg.Token,
		timeout:      timeout,
		now:          now,
		openDuration: openDuration,
		sem:          make(chan struct{}, maxInflight),
		queueSize:    queueSize,
	}
	if strings.TrimSpace(cfg.Socket) != "" {
		socket := strings.TrimSpace(cfg.Socket)
		if err := validateUnixSocket(socket); err != nil {
			s.configErr = err
			return s
		}
		s.baseURL = "http://unix"
		tr := &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socket)
			},
		}
		s.client = &http.Client{
			Transport: tr,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		return s
	}
	rawURL := strings.TrimSpace(cfg.URL)
	if rawURL == "" {
		s.configErr = ErrUnavailable
		return s
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		s.configErr = fmt.Errorf("%w: invalid sidecar URL", ErrUnavailable)
		return s
	}
	host := u.Hostname()
	loopback := host == "127.0.0.1" || host == "::1" || host == "localhost"
	if u.Scheme == "http" && !loopback {
		s.configErr = fmt.Errorf("%w: non-loopback HTTP sidecar URL", ErrUnavailable)
		return s
	}
	if u.Scheme == "https" && !loopback && strings.TrimSpace(cfg.Token) == "" {
		s.configErr = fmt.Errorf("%w: remote HTTPS sidecar requires token", ErrUnavailable)
		return s
	}
	s.baseURL = strings.TrimRight(rawURL, "/")
	var hc *http.Client
	if cfg.HTTPClient != nil {
		cloned := *cfg.HTTPClient
		hc = &cloned
	} else {
		hc = &http.Client{}
	}
	hc.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	s.client = hc
	return s
}

func (s *SidecarSolver) acquire(ctx context.Context) error {
	select {
	case s.sem <- struct{}{}:
		return nil
	default:
	}
	s.queueMu.Lock()
	if s.waiting >= s.queueSize {
		s.queueMu.Unlock()
		return fmt.Errorf("%w: sidecar queue full", ErrTransient)
	}
	s.waiting++
	s.queueMu.Unlock()
	select {
	case s.sem <- struct{}{}:
		s.queueMu.Lock()
		s.waiting--
		s.queueMu.Unlock()
		return nil
	case <-ctx.Done():
		s.queueMu.Lock()
		s.waiting--
		s.queueMu.Unlock()
		return fmt.Errorf("%w: %v", ErrTransient, ctx.Err())
	}
}

func (s *SidecarSolver) release() {
	<-s.sem
}

func (s *SidecarSolver) pruneLocked(now time.Time) {
	cutoff := now.Add(-60 * time.Second)
	keep := s.samples[:0]
	for _, sample := range s.samples {
		if sample.at.After(cutoff) || sample.at.Equal(cutoff) {
			keep = append(keep, sample)
		}
	}
	s.samples = keep
}

func (s *SidecarSolver) allowRequest() (probe bool, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	switch s.state {
	case breakerClosed:
		return false, true
	case breakerOpen:
		if now.Before(s.openUntil) {
			return false, false
		}
		s.state = breakerHalfOpen
		s.probeInFlight = true
		return true, true
	case breakerHalfOpen:
		if s.probeInFlight {
			return false, false
		}
		s.probeInFlight = true
		return true, true
	default:
		return false, false
	}
}

func (s *SidecarSolver) recordSuccess(probe bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if probe || s.state == breakerHalfOpen {
		s.state = breakerClosed
		s.openUntil = time.Time{}
		s.probeInFlight = false
		s.consecutiveFailures = 0
		s.samples = nil
		return
	}
	if s.state == breakerOpen {
		return
	}
	now := s.now()
	s.consecutiveFailures = 0
	s.samples = append(s.samples, breakerSample{at: now, ok: true})
	s.pruneLocked(now)
}

func (s *SidecarSolver) recordFailure(probe bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if probe || s.state == breakerHalfOpen {
		s.state = breakerOpen
		s.openUntil = now.Add(s.openDuration)
		s.probeInFlight = false
		s.consecutiveFailures = 0
		s.samples = nil
		return
	}
	if s.state == breakerOpen {
		return
	}
	s.consecutiveFailures++
	s.samples = append(s.samples, breakerSample{at: now, ok: false})
	s.pruneLocked(now)
	if s.consecutiveFailures >= 5 {
		s.tripLocked(now)
		return
	}
	if len(s.samples) >= 4 {
		successes := 0
		for _, sample := range s.samples {
			if sample.ok {
				successes++
			}
		}
		if successes*2 < len(s.samples) {
			s.tripLocked(now)
		}
	}
}

func (s *SidecarSolver) tripLocked(now time.Time) {
	s.state = breakerOpen
	s.openUntil = now.Add(s.openDuration)
	s.probeInFlight = false
	s.consecutiveFailures = 0
	s.samples = nil
}

func (s *SidecarSolver) noteOutput(code string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if validCaptchaCode(code) {
		s.consecutiveInvalid = 0
	} else {
		s.consecutiveInvalid++
	}
}

func (s *SidecarSolver) ConsecutiveInvalidOutputs() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.consecutiveInvalid
}

func (s *SidecarSolver) Solve(ctx context.Context, image []byte) (string, error) {
	if s.configErr != nil {
		return "", s.configErr
	}
	if err := s.acquire(ctx); err != nil {
		return "", err
	}
	defer s.release()
	probe, ok := s.allowRequest()
	if !ok {
		return "", fmt.Errorf("%w: circuit open or half-open probe in flight", ErrTransient)
	}
	timeout := s.timeout
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	contentType := "image/png"
	if bytes.HasPrefix(image, jpegMagic) {
		contentType = "image/jpeg"
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, s.baseURL+"/v1/solve", bytes.NewReader(image))
	if err != nil {
		s.recordFailure(probe)
		return "", fmt.Errorf("%w: build request: %v", ErrTransient, err)
	}
	req.Header.Set("Content-Type", contentType)
	if s.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.token)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		s.recordFailure(probe)
		return "", fmt.Errorf("%w: request failed: %v", ErrTransient, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		s.recordFailure(probe)
		return "", fmt.Errorf("%w: sidecar status %d", ErrTransient, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		s.recordFailure(probe)
		return "", fmt.Errorf("%w: read response: %v", ErrTransient, err)
	}
	var payload struct {
		Code *string `json:"code"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || payload.Code == nil {
		s.recordFailure(probe)
		return "", fmt.Errorf("%w: malformed sidecar response", ErrTransient)
	}
	s.recordSuccess(probe)
	code := strings.TrimSpace(*payload.Code)
	s.noteOutput(code)
	return code, nil
}

// Health checks GET /healthz. It does not interact with the breaker.
func (s *SidecarSolver) Health(ctx context.Context) error {
	if s.configErr != nil {
		return s.configErr
	}
	reqCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, s.baseURL+"/healthz", nil)
	if err != nil {
		return fmt.Errorf("%w: build health request: %v", ErrTransient, err)
	}
	if s.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.token)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: health request failed: %v", ErrTransient, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: sidecar health status %d", ErrTransient, resp.StatusCode)
	}
	return nil
}
