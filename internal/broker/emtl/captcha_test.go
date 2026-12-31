package emtl

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSidecarSolveHTTPProtocol(t *testing.T) {
	var mu sync.Mutex
	var gotPath, gotAuth, gotCT, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotCT = r.Header.Get("Content-Type")
		gotBody = string(body)
		mu.Unlock()
		if r.URL.Path == "/v1/solve" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"code":"AB12CD"}`)
		}
	}))
	defer srv.Close()
	s := NewSidecarSolver(SidecarConfig{URL: srv.URL, Token: "tok", Timeout: time.Second})
	png := tinyPNG(t)
	code, err := s.Solve(context.Background(), png)
	if err != nil {
		t.Fatal(err)
	}
	if code != "AB12CD" {
		t.Fatalf("code = %q", code)
	}
	mu.Lock()
	if gotPath != "/v1/solve" || gotAuth != "Bearer tok" || !strings.HasPrefix(gotCT, "image/png") || gotBody != string(png) {
		mu.Unlock()
		t.Fatalf("request mismatch: path=%q auth=%q ct=%q bodylen=%d", gotPath, gotAuth, gotCT, len(gotBody))
	}
	mu.Unlock()
	if err := s.Health(context.Background()); err != nil {
		t.Fatalf("health: %v", err)
	}
}

func TestSidecarHealthzAndErrors(t *testing.T) {
	status := 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" && r.URL.Path != "/v1/solve" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == "/healthz" {
			w.WriteHeader(status)
			return
		}
		w.WriteHeader(500)
	}))
	defer srv.Close()
	s := NewSidecarSolver(SidecarConfig{URL: srv.URL, Timeout: time.Second})
	if err := s.Health(context.Background()); err != nil {
		t.Fatal(err)
	}
	status = 503
	if err := s.Health(context.Background()); !errors.Is(err, ErrTransient) {
		t.Fatalf("health 503 err=%v", err)
	}
	if _, err := s.Solve(context.Background(), []byte("x")); !errors.Is(err, ErrTransient) {
		t.Fatalf("solve 500 err=%v", err)
	}
}

func TestSidecarProtocolErrorsAndInvalidOutput(t *testing.T) {
	body := `{"code":"OK12"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	s := NewSidecarSolver(SidecarConfig{URL: srv.URL, Timeout: time.Second})
	code, err := s.Solve(context.Background(), []byte("x"))
	if err != nil || code != "OK12" || s.ConsecutiveInvalidOutputs() != 0 {
		t.Fatalf("solve=%q err=%v invalid=%d", code, err, s.ConsecutiveInvalidOutputs())
	}
	body = `{"code":""}`
	code, err = s.Solve(context.Background(), []byte("x"))
	if err != nil || code != "" || s.ConsecutiveInvalidOutputs() != 1 {
		t.Fatalf("empty code solve=%q err=%v invalid=%d", code, err, s.ConsecutiveInvalidOutputs())
	}
	body = `{"code":"1234567"}`
	_, _ = s.Solve(context.Background(), []byte("x"))
	if s.ConsecutiveInvalidOutputs() != 2 {
		t.Fatalf("invalid count=%d want 2", s.ConsecutiveInvalidOutputs())
	}
	body = `{"code":"GOOD"}`
	_, _ = s.Solve(context.Background(), []byte("x"))
	if s.ConsecutiveInvalidOutputs() != 0 {
		t.Fatalf("valid code should reset invalid count")
	}
	for _, bad := range []string{`not json`, `{"nope":1}`} {
		body = bad
		// use a fresh solver so breaker state from prior failures is clean
		s2 := NewSidecarSolver(SidecarConfig{URL: srv.URL, Timeout: time.Second})
		if _, err := s2.Solve(context.Background(), []byte("x")); !errors.Is(err, ErrTransient) {
			t.Fatalf("bad body %q err=%v", bad, err)
		}
	}
}

func TestSidecarTimeoutAndUnconfigured(t *testing.T) {
	unconfigured := NewSidecarSolver(SidecarConfig{})
	if _, err := unconfigured.Solve(context.Background(), []byte("x")); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("unconfigured solve err=%v", err)
	}
	if err := unconfigured.Health(context.Background()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("unconfigured health err=%v", err)
	}
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-block:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(block)
	s := NewSidecarSolver(SidecarConfig{URL: srv.URL, Timeout: 30 * time.Millisecond})
	start := time.Now()
	if _, err := s.Solve(context.Background(), []byte("x")); !errors.Is(err, ErrTransient) {
		t.Fatalf("timeout err=%v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("timeout took too long")
	}
}

func TestSidecarBreakerHalfOpenRecovery(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	fail := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		f := fail
		mu.Unlock()
		if f {
			w.WriteHeader(500)
			return
		}
		_, _ = io.WriteString(w, `{"code":"ABCD"}`)
	}))
	defer srv.Close()
	s := NewSidecarSolver(SidecarConfig{
		URL:          srv.URL,
		Timeout:      time.Second,
		OpenDuration: time.Second,
		Now:          func() time.Time { return now },
	})
	for i := 0; i < 5; i++ {
		if _, err := s.Solve(context.Background(), []byte("x")); !errors.Is(err, ErrTransient) {
			t.Fatalf("fail %d err=%v", i, err)
		}
	}
	if _, err := s.Solve(context.Background(), []byte("x")); !errors.Is(err, ErrTransient) {
		t.Fatalf("open circuit should fail fast: %v", err)
	}
	now = now.Add(2 * time.Second)
	mu.Lock()
	fail = false
	mu.Unlock()
	code, err := s.Solve(context.Background(), []byte("x"))
	if err != nil || code != "ABCD" {
		t.Fatalf("half-open probe: code=%q err=%v", code, err)
	}
	// circuit should now be closed and allow normal requests
	if _, err := s.Solve(context.Background(), []byte("x")); err != nil {
		t.Fatalf("after recovery: %v", err)
	}
}

func TestSidecarUnixSocket(t *testing.T) {
	dir := t.TempDir()
	_ = os.Chmod(dir, 0o700)
	sock := filepath.Join(dir, "ocr.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Skipf("unix socket unavailable: %v", err)
	}
	defer ln.Close()
	_ = os.Chmod(sock, 0600)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/solve" {
			body, _ := io.ReadAll(r.Body)
			if string(body) != "raw-image" {
				http.Error(w, "bad body", 400)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"code": "U12S"})
			return
		}
		http.NotFound(w, r)
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	s := NewSidecarSolver(SidecarConfig{Socket: sock, Token: "t", Timeout: time.Second})
	code, err := s.Solve(context.Background(), []byte("raw-image"))
	if err != nil || code != "U12S" {
		t.Fatalf("unix solve code=%q err=%v", code, err)
	}
}
