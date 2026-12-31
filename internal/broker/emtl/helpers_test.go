package emtl

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

type recReq struct {
	Method      string
	Path        string
	Query       string
	RawBody     string
	Order       []string
	Form        map[string]string
	Cookie      string
	Host        string
	Origin      string
	UserAgent   string
	XRW         string
	Referer     string
	ContentType string
}

func recordRequest(r *http.Request) recReq {
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	raw := string(body)
	vals, _ := url.ParseQuery(raw)
	form := make(map[string]string, len(vals))
	for k, v := range vals {
		if len(v) > 0 {
			form[k] = v[0]
		}
	}
	order := make([]string, 0)
	if raw != "" {
		for _, part := range strings.Split(raw, "&") {
			if part == "" {
				continue
			}
			name, _, _ := strings.Cut(part, "=")
			decoded, _ := url.QueryUnescape(name)
			order = append(order, decoded)
		}
	}
	return recReq{
		Method:      r.Method,
		Path:        r.URL.Path,
		Query:       r.URL.RawQuery,
		RawBody:     raw,
		Order:       order,
		Form:        form,
		Cookie:      r.Header.Get("Cookie"),
		Host:        r.Host,
		Origin:      r.Header.Get("Origin"),
		UserAgent:   r.Header.Get("User-Agent"),
		XRW:         r.Header.Get("X-Requested-With"),
		Referer:     r.Header.Get("Referer"),
		ContentType: r.Header.Get("Content-Type"),
	}
}

type reqLog struct {
	mu   sync.Mutex
	reqs []recReq
}

func (l *reqLog) add(r recReq) {
	l.mu.Lock()
	l.reqs = append(l.reqs, r)
	l.mu.Unlock()
}

func (l *reqLog) all() []recReq {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]recReq, len(l.reqs))
	copy(out, l.reqs)
	return out
}

func (l *reqLog) countPath(path string) int {
	n := 0
	for _, r := range l.all() {
		if r.Path == path {
			n++
		}
	}
	return n
}

func tinyPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 80, 24))
	for x := 0; x < 80; x++ {
		for y := 0; y < 24; y++ {
			img.Set(x, y, color.RGBA{R: 20, G: 40, B: 60, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func noopSleep(records *[]time.Duration) func(context.Context, time.Duration) error {
	return func(_ context.Context, d time.Duration) error {
		if records != nil {
			*records = append(*records, d)
		}
		return nil
	}
}

func writeJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = io.WriteString(w, body)
}

func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func loginSuccessMux(t *testing.T, log *reqLog, png []byte, key string) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := recordRequest(r)
		log.add(rec)
		switch r.URL.Path {
		case "/Login/YZM":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(png)
		case "/Login/AuthenticationSec":
			http.SetCookie(w, &http.Cookie{Name: "EM_SESSION", Value: "sess1", Path: "/"})
			writeJSON(w, `{"Status":0,"Message":""}`)
		case "/Trade/Buy":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprintf(w, `<input id="em_validatekey" type="hidden" value="%s">`, key)
		default:
			http.NotFound(w, r)
		}
	})
}

func hasCookie(cookie, name, value string) bool {
	return strings.Contains(cookie, name+"="+value)
}

func newSeededAdapter(t *testing.T, handler http.HandlerFunc, key string) (*Adapter, *httptest.Server, *reqLog) {
	t.Helper()
	log := &reqLog{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.add(recordRequest(r))
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	a := NewAdapter(Config{BaseURL: srv.URL, Captcha: FixedCodeSolver{Code: "AB12"}, Sleep: noopSleep(nil)})
	a.client.mu.Lock()
	a.client.validateKey = key
	a.client.mu.Unlock()
	return a, srv, log
}

func formValue(r recReq, name string) string {
	return r.Form[name]
}

func newTestServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

func newTestServerWithLog(t *testing.T, log *reqLog, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	return newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		log.add(recordRequest(r))
		handler(w, r)
	})
}

func newAdapterForServer(t *testing.T, baseURL, key string) *Adapter {
	t.Helper()
	a := NewAdapter(Config{BaseURL: baseURL, Captcha: FixedCodeSolver{Code: "AB12"}, Sleep: noopSleep(nil)})
	a.client.mu.Lock()
	a.client.validateKey = key
	a.client.mu.Unlock()
	return a
}
