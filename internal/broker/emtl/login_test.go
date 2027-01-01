package emtl

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
)

func TestLoginSuccessFormHeadersCookieAndNoCaptchaCookie(t *testing.T) {
	png := tinyPNG(t)
	log := &reqLog{}
	srv := httptest.NewServer(loginSuccessMux(t, log, png, "KEY123"))
	defer srv.Close()
	var sleeps []time.Duration
	a := NewAdapter(Config{BaseURL: srv.URL, Captcha: FixedCodeSolver{Code: "AB12"}, Sleep: noopSleep(&sleeps)})
	state, err := a.Login(context.Background(), broker.LoginRequest{
		Credential:  broker.Credential{Username: "  user1  ", Password: "  pass123  "},
		MaxAttempts: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if state.Status != broker.SessionOnline || a.SessionState().Status != broker.SessionOnline {
		t.Fatalf("state = %+v", state)
	}
	if a.client.ValidateKey() != "KEY123" {
		t.Fatalf("validate key = %q", a.client.ValidateKey())
	}
	if len(sleeps) != 0 {
		t.Fatalf("unexpected sleep count %d", len(sleeps))
	}
	reqs := log.all()
	if len(reqs) != 3 {
		t.Fatalf("request count = %d: %+v", len(reqs), reqs)
	}
	captcha, login, trade := reqs[0], reqs[1], reqs[2]
	if captcha.Method != "GET" || captcha.Path != "/Login/YZM" || !strings.HasPrefix(captcha.Query, "randNum=") {
		t.Fatalf("captcha request: %+v", captcha)
	}
	if captcha.Cookie != "" {
		t.Fatalf("captcha request must not send session cookie: %q", captcha.Cookie)
	}
	if captcha.XRW != "" || captcha.ContentType != "" {
		t.Fatalf("captcha extra headers: %+v", captcha)
	}
	if captcha.Host != baseHost || captcha.Origin != baseOrigin || captcha.UserAgent != userAgent {
		t.Fatalf("captcha base headers: %+v", captcha)
	}
	u := strings.TrimPrefix(captcha.Query, "randNum=")
	if !strings.Contains(u, ".") {
		t.Fatalf("randNumber should be float formatted: %q", u)
	}
	if login.Method != "POST" || login.Path != "/Login/Authentication" || login.Query != "validatekey=" {
		t.Fatalf("login request: %+v", login)
	}
	wantOrder := []string{"userId", "password", "randNumber", "identifyCode", "duration", "authCode", "type", "secInfo"}
	if strings.Join(login.Order, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("login field order = %v, want %v", login.Order, wantOrder)
	}
	if login.Form["userId"] != "user1" || login.Form["identifyCode"] != "AB12" ||
		login.Form["duration"] != "180" || login.Form["authCode"] != "" ||
		login.Form["type"] != "Z" || login.Form["secInfo"] != "" {
		t.Fatalf("login form = %+v", login.Form)
	}
	if login.Form["randNumber"] != u {
		t.Fatalf("randNumber mismatch: %q vs %q", login.Form["randNumber"], u)
	}
	ct, err := base64.StdEncoding.DecodeString(login.Form["password"])
	if err != nil || len(ct) != 128 || login.Form["password"] == "pass123" {
		t.Fatalf("password ciphertext len=%d err=%v", len(ct), err)
	}
	if login.XRW != "XMLHttpRequest" || !strings.HasPrefix(login.ContentType, "application/x-www-form-urlencoded") {
		t.Fatalf("login headers: %+v", login)
	}
	if login.Referer != "https://jywg.18.cn/Login?el=1&clear=&returl=%2fTrade%2fBuy" {
		t.Fatalf("referer = %q", login.Referer)
	}
	if login.Origin != "https://jywg.18.cn" || login.Host != "jywg.18.cn" || login.UserAgent != userAgent {
		t.Fatalf("headers = %+v", login)
	}
	if trade.Method != "GET" || trade.Path != "/Trade/Buy" || !hasCookie(trade.Cookie, "EM_SESSION", "sess1") {
		t.Fatalf("trade page request: %+v", trade)
	}
}

func TestLoginMaxAttemptsTruncatesPostsAndSleeps(t *testing.T) {
	png := tinyPNG(t)
	for _, maxAttempts := range []int{1, 2, 3} {
		t.Run(fmt.Sprintf("max-%d", maxAttempts), func(t *testing.T) {
			log := &reqLog{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				log.add(recordRequest(r))
				switch r.URL.Path {
				case "/Login/YZM":
					w.Header().Set("Content-Type", "image/png")
					_, _ = w.Write(png)
				case "/Login/Authentication":
					writeJSON(w, `{"Status":"-1","Message":"您输入的信息有误，请重新输入!"}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			var sleeps []time.Duration
			a := NewAdapter(Config{BaseURL: srv.URL, Captcha: FixedCodeSolver{Code: "AB12"}, Sleep: noopSleep(&sleeps)})
			_, err := a.Login(context.Background(), broker.LoginRequest{
				Credential:  broker.Credential{Username: "user1", Password: "pass"},
				MaxAttempts: maxAttempts,
			})
			be, ok := err.(*broker.BrokerError)
			if !ok {
				t.Fatalf("err type %T %v", err, err)
			}
			if be.Kind != broker.ErrCaptchaFailed || be.MaybeSent || be.LoginAttempts != maxAttempts {
				t.Fatalf("broker error = %+v", be)
			}
			if got := log.countPath("/Login/Authentication"); got != maxAttempts {
				t.Fatalf("POST count = %d, want %d", got, maxAttempts)
			}
			if got := log.countPath("/Login/YZM"); got != maxAttempts {
				t.Fatalf("YZM count = %d, want %d", got, maxAttempts)
			}
			// Rust sleeps after every failed attempt, including the last one.
			if len(sleeps) != maxAttempts {
				t.Fatalf("sleep count = %d, want %d", len(sleeps), maxAttempts)
			}
			for _, d := range sleeps {
				if d != 300*time.Millisecond {
					t.Fatalf("sleep duration %v", d)
				}
			}
		})
	}
}

func TestLoginMissingValidateKeyRetries(t *testing.T) {
	png := tinyPNG(t)
	log := &reqLog{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.add(recordRequest(r))
		switch r.URL.Path {
		case "/Login/YZM":
			_, _ = w.Write(png)
		case "/Login/Authentication":
			http.SetCookie(w, &http.Cookie{Name: "EM_SESSION", Value: "s", Path: "/"})
			writeJSON(w, `{"Status":0}`)
		case "/Trade/Buy":
			_, _ = io.WriteString(w, "<html>no validate key</html>")
		}
	}))
	defer srv.Close()
	a := NewAdapter(Config{BaseURL: srv.URL, Captcha: FixedCodeSolver{Code: "AB12"}, Sleep: noopSleep(nil)})
	_, err := a.Login(context.Background(), broker.LoginRequest{Credential: broker.Credential{Username: "u", Password: "p"}, MaxAttempts: 2})
	be := err.(*broker.BrokerError)
	if be.Kind != broker.ErrCaptchaFailed || be.LoginAttempts != 2 || be.MaybeSent {
		t.Fatalf("err = %+v", be)
	}
	if log.countPath("/Login/Authentication") != 2 || log.countPath("/Trade/Buy") != 2 {
		t.Fatalf("paths: %+v", log.all())
	}
	if a.SessionState().Status != broker.SessionOffline {
		t.Fatal("session should be offline after login failure")
	}
}

func TestLoginSubmitsSolverCodeUnchanged(t *testing.T) {
	png := tinyPNG(t)
	codes := []string{"", "   ", "AB-12", "ABCDEFG", "5i27"}
	for _, code := range codes {
		t.Run(fmt.Sprintf("code-%q", code), func(t *testing.T) {
			log := &reqLog{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				log.add(recordRequest(r))
				switch r.URL.Path {
				case "/Login/YZM":
					w.Header().Set("Content-Type", "image/png")
					_, _ = w.Write(png)
				case "/Login/Authentication":
					writeJSON(w, `{"Status":-1,"Message":"bad"}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			var sleeps []time.Duration
			a := NewAdapter(Config{BaseURL: srv.URL, Captcha: FixedCodeSolver{Code: code}, Sleep: noopSleep(&sleeps)})
			_, err := a.Login(context.Background(), broker.LoginRequest{Credential: broker.Credential{Username: "u", Password: "p"}, MaxAttempts: 1})
			be := err.(*broker.BrokerError)
			if be.Kind != broker.ErrCaptchaFailed || be.LoginAttempts != 1 {
				t.Fatalf("err = %+v", be)
			}
			reqs := log.all()
			if len(reqs) != 2 || reqs[1].Path != "/Login/Authentication" {
				t.Fatalf("requests: %+v", reqs)
			}
			if reqs[1].Form["identifyCode"] != code {
				t.Fatalf("identifyCode = %q, want %q", reqs[1].Form["identifyCode"], code)
			}
			if len(sleeps) != 1 {
				t.Fatalf("sleeps = %d, want 1", len(sleeps))
			}
		})
	}
}

type errSolver struct{ err error }

func (s errSolver) Solve(_ context.Context, _ []byte) (string, error) { return "", s.err }

func TestLoginSolverUnavailableAndTransient(t *testing.T) {
	log := &reqLog{}
	png := tinyPNG(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.add(recordRequest(r))
		if r.URL.Path == "/Login/YZM" {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(png)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	a := NewAdapter(Config{BaseURL: srv.URL, Captcha: UnavailableSolver{}})
	_, err := a.Login(context.Background(), broker.LoginRequest{Credential: broker.Credential{Username: "u", Password: "p"}, MaxAttempts: 8})
	be := err.(*broker.BrokerError)
	if be.Kind != broker.ErrInvalidInput || be.LoginAttempts != 0 || be.MaybeSent {
		t.Fatalf("unavailable err = %+v", be)
	}
	// Rust still fetches a captcha image before invoking the solver.
	if log.countPath("/Login/YZM") != 1 || log.countPath("/Login/Authentication") != 0 {
		t.Fatalf("requests = %+v", log.all())
	}

	log = &reqLog{}
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.add(recordRequest(r))
		if r.URL.Path == "/Login/YZM" {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(png)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv2.Close()

	a = NewAdapter(Config{BaseURL: srv2.URL, Captcha: errSolver{err: fmt.Errorf("%w: timeout", ErrTransient)}, Sleep: noopSleep(nil)})
	_, err = a.Login(context.Background(), broker.LoginRequest{Credential: broker.Credential{Username: "u", Password: "p"}, MaxAttempts: 8})
	be = err.(*broker.BrokerError)
	if be.Kind != broker.ErrCaptchaUnavailable || be.LoginAttempts != 0 || be.MaybeSent {
		t.Fatalf("transient err = %+v", be)
	}
	if log.countPath("/Login/Authentication") != 0 {
		t.Fatal("transient solver must not POST")
	}

	log = &reqLog{}
	srv3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.add(recordRequest(r))
		if r.URL.Path == "/Login/YZM" {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(png)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv3.Close()
	a = NewAdapter(Config{BaseURL: srv3.URL, Captcha: errSolver{err: ErrUnavailable}})
	_, err = a.Login(context.Background(), broker.LoginRequest{Credential: broker.Credential{Username: "u", Password: "p"}})
	be = err.(*broker.BrokerError)
	if be.Kind != broker.ErrInvalidInput || be.LoginAttempts != 0 {
		t.Fatalf("ErrUnavailable err = %+v", be)
	}
}

func TestLoginBrokenSolverAbortsWithoutPost(t *testing.T) {
	png := tinyPNG(t)
	log := &reqLog{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.add(recordRequest(r))
		if r.URL.Path == "/Login/YZM" {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(png)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	b := NewClient(Config{BaseURL: srv.URL, Captcha: errSolver{err: errors.New("ocr exploded")}})
	_, err := b.Login(context.Background(), "alice", "hunter2")
	if err == nil || !strings.Contains(err.Error(), "ocr exploded") {
		t.Fatalf("err = %v", err)
	}
	if log.countPath("/Login/Authentication") != 0 {
		t.Fatalf("solver failure must not POST: %+v", log.all())
	}
}

func TestLoginHTTP429And500(t *testing.T) {
	png := tinyPNG(t)
	for _, status := range []int{429, 500} {
		t.Run(fmt.Sprintf("status-%d", status), func(t *testing.T) {
			log := &reqLog{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				log.add(recordRequest(r))
				switch r.URL.Path {
				case "/Login/YZM":
					w.Header().Set("Content-Type", "image/png")
					_, _ = w.Write(png)
				case "/Login/Authentication":
					if status == http.StatusTooManyRequests {
						w.Header().Set("Retry-After", "7")
					}
					w.WriteHeader(status)
					_, _ = io.WriteString(w, "busy")
				}
			}))
			defer srv.Close()
			var sleeps []time.Duration
			a := NewAdapter(Config{BaseURL: srv.URL, Captcha: FixedCodeSolver{Code: "AB12"}, Sleep: noopSleep(&sleeps)})
			_, err := a.Login(context.Background(), broker.LoginRequest{Credential: broker.Credential{Username: "u", Password: "p"}, MaxAttempts: 2})
			be := err.(*broker.BrokerError)
			// Rust converts login Api errors (including HTTP non-200) to LoginFailed and retries.
			if be.Kind != broker.ErrCaptchaFailed || be.LoginAttempts != 2 || be.MaybeSent {
				t.Fatalf("err = %+v", be)
			}
			if log.countPath("/Login/Authentication") != 2 || len(sleeps) != 2 {
				t.Fatalf("posts=%d sleeps=%d", log.countPath("/Login/Authentication"), len(sleeps))
			}
		})
	}
}

func TestLoginLocalAuthFailure(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.NotFound(w, r)
	}))
	defer srv.Close()
	a := NewAdapter(Config{BaseURL: srv.URL, Captcha: FixedCodeSolver{Code: "AB12"}})
	for _, cred := range []broker.Credential{
		{},
		{Username: "u", Password: ""},
		{Username: "bad name", Password: "p"},
	} {
		_, err := a.Login(context.Background(), broker.LoginRequest{Credential: cred, MaxAttempts: 1})
		be, ok := err.(*broker.BrokerError)
		if !ok || be.Kind != broker.ErrAuthFailed || be.MaybeSent || be.LoginAttempts != 0 {
			t.Fatalf("cred %+v err = %#v", cred, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("local auth failure should not hit network: %d", hits.Load())
	}
}

func TestLoginRequiredForSessionOperations(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.NotFound(w, r)
	}))
	defer srv.Close()
	a := NewAdapter(Config{BaseURL: srv.URL, Captcha: FixedCodeSolver{Code: "AB12"}})
	_, err := a.Snapshot(context.Background())
	be, ok := err.(*broker.BrokerError)
	if !ok || be.Kind != broker.ErrSessionExpired || be.MaybeSent {
		t.Fatalf("snapshot err = %#v", err)
	}
	if hits.Load() != 0 {
		t.Fatal("missing validate key must not trigger implicit login or request")
	}
}

func TestLoginEnvFallback(t *testing.T) {
	png := tinyPNG(t)
	log := &reqLog{}
	srv := httptest.NewServer(loginSuccessMux(t, log, png, "K"))
	defer srv.Close()
	t.Setenv("EM_USERNAME", "env-user")
	t.Setenv("EM_PASSWORD", "env-pass")
	c := NewClient(Config{BaseURL: srv.URL, Captcha: FixedCodeSolver{Code: "1234"}, Sleep: noopSleep(nil)})
	if _, err := c.Login(context.Background(), "", ""); err != nil {
		t.Fatal(err)
	}
	reqs := log.all()
	var loginReq *recReq
	for i := range reqs {
		if reqs[i].Path == "/Login/Authentication" {
			loginReq = &reqs[i]
		}
	}
	if loginReq == nil || loginReq.Form["userId"] != "env-user" || strings.Contains(loginReq.RawBody, "env-pass") {
		t.Fatalf("login request = %+v", loginReq)
	}
	if c.Username() != "env-user" {
		t.Fatalf("username = %q", c.Username())
	}
}

func TestRenewCheckSessionBehaviour(t *testing.T) {
	png := tinyPNG(t)
	newLoginServer := func(assetHandler func(w http.ResponseWriter, r *http.Request), key string) (*httptest.Server, *reqLog) {
		log := &reqLog{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			log.add(recordRequest(r))
			switch r.URL.Path {
			case "/Login/YZM":
				w.Header().Set("Content-Type", "image/png")
				_, _ = w.Write(png)
			case "/Login/Authentication":
				http.SetCookie(w, &http.Cookie{Name: "EM_SESSION", Value: "s", Path: "/"})
				writeJSON(w, `{"Status":0}`)
			case "/Trade/Buy":
				_, _ = fmt.Fprintf(w, `<input id="em_validatekey" type="hidden" value="%s">`, key)
			case "/Com/queryAssetAndPositionV1":
				assetHandler(w, r)
			default:
				http.NotFound(w, r)
			}
		}))
		return srv, log
	}
	assetOK := func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, `{"Status":0,"Data":[{"Kyzj":"0.00","positions":[]}]}`)
	}

	t.Run("check-session-ok-no-relogin", func(t *testing.T) {
		srv, log := newLoginServer(assetOK, "K1")
		defer srv.Close()
		a := NewAdapter(Config{BaseURL: srv.URL, Captcha: FixedCodeSolver{Code: "AB12"}, Sleep: noopSleep(nil)})
		_, err := a.Login(context.Background(), broker.LoginRequest{Credential: broker.Credential{Username: "u", Password: "p"}, MaxAttempts: 1})
		requireNoError(t, err)
		state, err := a.Renew(context.Background(), broker.RenewRequest{MaxAttempts: 1})
		requireNoError(t, err)
		if state.Status != broker.SessionOnline || log.countPath("/Login/Authentication") != 1 || log.countPath("/Com/queryAssetAndPositionV1") != 1 {
			t.Fatalf("state=%+v reqs=%+v", state, log.all())
		}
	})

	t.Run("non-json-preserves-session", func(t *testing.T) {
		srv, log := newLoginServer(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "not-json")
		}, "K1")
		defer srv.Close()
		a := NewAdapter(Config{BaseURL: srv.URL, Captcha: FixedCodeSolver{Code: "AB12"}, Sleep: noopSleep(nil)})
		_, err := a.Login(context.Background(), broker.LoginRequest{Credential: broker.Credential{Username: "u", Password: "p"}, MaxAttempts: 1})
		requireNoError(t, err)
		state, err := a.Renew(context.Background(), broker.RenewRequest{MaxAttempts: 1})
		// Rust check_session only looks at check_resp; a 200 non-JSON body is valid.
		requireNoError(t, err)
		if state.Status != broker.SessionOnline || a.client.ValidateKey() != "K1" || log.countPath("/Login/Authentication") != 1 {
			t.Fatalf("state=%+v key=%q", state, a.client.ValidateKey())
		}
	})

	t.Run("transport-preserves-session", func(t *testing.T) {
		srv, _ := newLoginServer(assetOK, "K1")
		a := NewAdapter(Config{BaseURL: srv.URL, Captcha: FixedCodeSolver{Code: "AB12"}, Sleep: noopSleep(nil)})
		_, err := a.Login(context.Background(), broker.LoginRequest{Credential: broker.Credential{Username: "u", Password: "p"}, MaxAttempts: 1})
		requireNoError(t, err)
		srv.Close()
		state, err := a.Renew(context.Background(), broker.RenewRequest{MaxAttempts: 1})
		be := err.(*broker.BrokerError)
		if be.Kind != broker.ErrTransport || state.Status != broker.SessionOnline || a.client.ValidateKey() != "K1" {
			t.Fatalf("be=%+v state=%+v key=%q", be, state, a.client.ValidateKey())
		}
	})

	t.Run("session-expired-relogin-success", func(t *testing.T) {
		var loginCount atomic.Int32
		var key atomic.Value
		key.Store("K1")
		log := &reqLog{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			log.add(recordRequest(r))
			switch r.URL.Path {
			case "/Login/YZM":
				_, _ = w.Write(png)
			case "/Login/Authentication":
				loginCount.Add(1)
				http.SetCookie(w, &http.Cookie{Name: "EM_SESSION", Value: "s", Path: "/"})
				writeJSON(w, `{"Status":0}`)
			case "/Trade/Buy":
				_, _ = fmt.Fprintf(w, `<input id="em_validatekey" type="hidden" value="%s">`, key.Load().(string))
			case "/Com/queryAssetAndPositionV1":
				if loginCount.Load() == 1 {
					writeJSON(w, `{"Status":-2}`)
				} else {
					writeJSON(w, `{"Status":0,"Data":[{"Kyzj":"1.00","positions":[]}]}`)
				}
			}
		}))
		defer srv.Close()
		a := NewAdapter(Config{BaseURL: srv.URL, Captcha: FixedCodeSolver{Code: "AB12"}, Sleep: noopSleep(nil)})
		_, err := a.Login(context.Background(), broker.LoginRequest{Credential: broker.Credential{Username: "u", Password: "p"}, MaxAttempts: 1})
		requireNoError(t, err)
		key.Store("K2")
		state, err := a.Renew(context.Background(), broker.RenewRequest{MaxAttempts: 2})
		requireNoError(t, err)
		if state.Status != broker.SessionOnline || a.client.ValidateKey() != "K2" || loginCount.Load() != 2 || log.countPath("/Login/Authentication") != 2 {
			t.Fatalf("state=%+v key=%q logins=%d", state, a.client.ValidateKey(), loginCount.Load())
		}
	})

	t.Run("session-expired-relogin-failure-attempts", func(t *testing.T) {
		var loginCount atomic.Int32
		log := &reqLog{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			log.add(recordRequest(r))
			switch r.URL.Path {
			case "/Login/YZM":
				_, _ = w.Write(png)
			case "/Login/Authentication":
				n := loginCount.Add(1)
				if n == 1 {
					http.SetCookie(w, &http.Cookie{Name: "EM_SESSION", Value: "s", Path: "/"})
					writeJSON(w, `{"Status":0}`)
				} else {
					writeJSON(w, `{"Status":-1,"Message":"bad"}`)
				}
			case "/Trade/Buy":
				_, _ = io.WriteString(w, `<input id="em_validatekey" type="hidden" value="K1">`)
			case "/Com/queryAssetAndPositionV1":
				writeJSON(w, `{"Status":-2}`)
			}
		}))
		defer srv.Close()
		var sleeps []time.Duration
		a := NewAdapter(Config{BaseURL: srv.URL, Captcha: FixedCodeSolver{Code: "AB12"}, Sleep: noopSleep(&sleeps)})
		_, err := a.Login(context.Background(), broker.LoginRequest{Credential: broker.Credential{Username: "u", Password: "p"}, MaxAttempts: 1})
		requireNoError(t, err)
		state, err := a.Renew(context.Background(), broker.RenewRequest{MaxAttempts: 2})
		be := err.(*broker.BrokerError)
		if be.Kind != broker.ErrCaptchaFailed || be.LoginAttempts != 2 || be.MaybeSent {
			t.Fatalf("be = %+v", be)
		}
		if state.Status != broker.SessionOffline {
			t.Fatalf("state = %+v", state)
		}
		if a.client.ValidateKey() != "" || a.SessionState().Status != broker.SessionOffline {
			t.Fatalf("key should be cleared after relogin failure")
		}
	})

	t.Run("session-expired-no-credentials", func(t *testing.T) {
		srv, _ := newLoginServer(func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, `{"Status":-2}`)
		}, "K1")
		defer srv.Close()
		a := NewAdapter(Config{BaseURL: srv.URL, Captcha: FixedCodeSolver{Code: "AB12"}, Sleep: noopSleep(nil)})
		a.client.mu.Lock()
		a.client.validateKey = "SEED"
		a.client.mu.Unlock()
		_, err := a.Renew(context.Background(), broker.RenewRequest{MaxAttempts: 1})
		be := err.(*broker.BrokerError)
		if be.Kind != broker.ErrSessionExpired || be.MaybeSent {
			t.Fatalf("be = %+v", be)
		}
		// Rust re_login checks credentials before clearing validate_key.
		if a.client.ValidateKey() != "SEED" {
			t.Fatal("missing credentials must not clear key")
		}
	})
}

func TestContextCancellationIsTransportError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer srv.Close()
	a := NewAdapter(Config{BaseURL: srv.URL, Captcha: FixedCodeSolver{Code: "AB12"}, Timeout: 5 * time.Second})
	a.client.mu.Lock()
	a.client.validateKey = "K"
	a.client.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := a.Snapshot(ctx)
	var be *broker.BrokerError
	if !errors.As(err, &be) {
		t.Fatalf("err type %T", err)
	}
	if be.Kind != broker.ErrTransport || be.MaybeSent {
		t.Fatalf("err = %+v", be)
	}
	if a.client.ValidateKey() != "K" {
		t.Fatal("transport error must preserve session key")
	}
}
