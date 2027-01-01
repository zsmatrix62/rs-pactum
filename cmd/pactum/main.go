package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/account"
	"github.com/zsmatrix62/rs-pactum/internal/api"
	"github.com/zsmatrix62/rs-pactum/internal/broker"
	"github.com/zsmatrix62/rs-pactum/internal/broker/emtl/ocr"
	"github.com/zsmatrix62/rs-pactum/internal/clock"
	"github.com/zsmatrix62/rs-pactum/internal/config"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/engine"
	"github.com/zsmatrix62/rs-pactum/internal/market"
	"github.com/zsmatrix62/rs-pactum/internal/market/tdx"
	"github.com/zsmatrix62/rs-pactum/internal/store"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	switch cmd {
	case "serve":
		runServe(os.Args[2:])
	case "migrate":
		runMigrate(os.Args[2:])
	case "config":
		if len(os.Args) < 3 || os.Args[2] != "check" {
			usage()
			os.Exit(2)
		}
		runConfigCheck(os.Args[3:])
	case "caller":
		runCaller(os.Args[2:])
	case "rekey":
		runRekey(os.Args[2:])
	case "age":
		runAge(os.Args[2:])
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: pactum <serve|migrate|config check|caller|rekey|age> [flags]")
}

func setupLogger(cfg *config.Config) *slog.Logger {
	level := slog.LevelInfo
	switch strings.ToLower(cfg.Log.Level) {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	opts := &slog.HandlerOptions{Level: level, ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
		switch strings.ToLower(a.Key) {
		case "authorization", "api_key", "apikey", "password", "credentials", "token", "cookie", "validate_key", "ciphertext":
			return slog.String(a.Key, "[REDACTED]")
		}
		return a
	}}
	var h slog.Handler
	if strings.EqualFold(cfg.Log.Format, "text") {
		h = slog.NewTextHandler(os.Stderr, opts)
	} else {
		h = slog.NewJSONHandler(os.Stderr, opts)
	}
	return slog.New(h)
}

func loadKeyrings(cfg *config.Config) (*account.Keyring, *account.Keyring, error) {
	enc, err := account.NewKeyring(cfg.Keys.Encryption, cfg.Keys.EncryptionDefaultKeyID)
	if err != nil {
		return nil, nil, err
	}
	fp, err := account.NewKeyring(cfg.Keys.Fingerprint, cfg.Keys.FingerprintDefaultKeyID)
	if err != nil {
		return nil, nil, err
	}
	return enc, fp, nil
}

func runConfigCheck(args []string) {
	fs := flag.NewFlagSet("config check", flag.ExitOnError)
	cfgPath := fs.String("config", "", "config path")
	online := fs.Bool("online", false, "also check DSN connectivity/session params")
	_ = fs.Parse(args)
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config check failed:", err)
		os.Exit(1)
	}
	if _, _, err := loadKeyrings(cfg); err != nil {
		fmt.Fprintln(os.Stderr, "config check failed:", err)
		os.Exit(1)
	}
	if cfg.OCR.Mode == "internal" {
		if _, err := ocr.NewSolver(); err != nil {
			fmt.Fprintln(os.Stderr, "config check failed: ocr model:", err)
			os.Exit(1)
		}
	}
	if cfg.HTTP.TLS.Enabled {
		if err := config.ValidateTLSFiles(cfg.HTTP.TLS); err != nil {
			fmt.Fprintln(os.Stderr, "config check failed: tls:", err)
			os.Exit(1)
		}
	}
	if *online {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		for _, dsn := range []string{cfg.DB.DSN, cfg.DB.MigrateDSN} {
			if strings.TrimSpace(dsn) == "" {
				continue
			}
			st, err := store.Open(ctx, dsn)
			if err != nil {
				fmt.Fprintln(os.Stderr, "config check failed: db:", err)
				os.Exit(1)
			}
			_, err = st.AssertSession(ctx)
			_ = st.Close()
			if err != nil {
				fmt.Fprintln(os.Stderr, "config check failed: db session:", err)
				os.Exit(1)
			}
		}
	}
	fmt.Println("config ok")
}

func runMigrate(args []string) {
	fs := flag.NewFlagSet("migrate", flag.ExitOnError)
	cfgPath := fs.String("config", "", "config path")
	dryRun := fs.Bool("dry-run", false, "print plan without applying")
	_ = fs.Parse(args)
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "migrate:", err)
		os.Exit(1)
	}
	if err := cfg.RequireMigrateDSN(); err != nil {
		fmt.Fprintln(os.Stderr, "migrate:", err)
		os.Exit(1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	plans, err := store.Migrate(ctx, cfg.DB.MigrateDSN, *dryRun)
	if err != nil {
		fmt.Fprintln(os.Stderr, "migrate failed:", err)
		os.Exit(1)
	}
	for _, p := range plans {
		status := "pending"
		if p.Applied {
			status = "applied"
		} else if *dryRun {
			status = "would apply"
		}
		fmt.Printf("%04d %s %s\n", p.Version, p.Name, status)
	}
}

func runCaller(args []string) {
	if len(args) < 1 || (args[0] != "create" && args[0] != "rotate") {
		fmt.Fprintln(os.Stderr, "usage: pactum caller <create|rotate> --config ... [--id caller_id]")
		os.Exit(2)
	}
	op := args[0]
	fs := flag.NewFlagSet("caller", flag.ExitOnError)
	cfgPath := fs.String("config", "", "config path")
	id := fs.String("id", "", "caller id")
	_ = fs.Parse(args[1:])
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "caller:", err)
		os.Exit(1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	st, err := store.Open(ctx, cfg.DB.DSN)
	if err != nil {
		fmt.Fprintln(os.Stderr, "caller:", err)
		os.Exit(1)
	}
	defer st.Close()
	callerID := contract.CallerID(*id)
	if callerID == "" {
		suffix := make([]byte, 8)
		if _, err := rand.Read(suffix); err != nil {
			fmt.Fprintln(os.Stderr, "caller:", err)
			os.Exit(1)
		}
		callerID = contract.CallerID("clr_" + fmt.Sprintf("%x", suffix))
	}
	key, err := generateAPIKey()
	if err != nil {
		fmt.Fprintln(os.Stderr, "caller:", err)
		os.Exit(1)
	}
	hash := sha256.Sum256([]byte(key))
	now := time.Now().UTC()
	var kind contract.AuditKind
	if op == "create" {
		err = st.CreateCaller(ctx, callerID, hash, now)
		kind = contract.AuditCallerCreated
	} else {
		err = st.RotateCallerKey(ctx, callerID, hash, now)
		kind = contract.AuditCallerRotated
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "caller:", err)
		os.Exit(1)
	}
	payload, _ := json.Marshal(struct {
		CallerID string `json:"caller_id"`
	}{CallerID: string(callerID)})
	_ = st.AppendAudit(ctx, store.AuditInput{CallerID: &callerID, Kind: kind, Payload: payload, At: now})
	// The plaintext key is shown exactly once to the controlled terminal.
	fmt.Printf("caller_id=%s\napi_key=%s\n", callerID, key)
}

func generateAPIKey() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "pk_" + base64.RawURLEncoding.EncodeToString(b[:]), nil
}

func runRekey(args []string) {
	fs := flag.NewFlagSet("rekey", flag.ExitOnError)
	cfgPath := fs.String("config", "", "config path")
	from := fs.String("from", "", "old key_id")
	to := fs.String("to", "", "new key_id")
	batch := fs.Int("batch", 100, "batch size")
	_ = fs.Parse(args)
	if *from == "" || *to == "" || *from == *to {
		fmt.Fprintln(os.Stderr, "rekey requires distinct --from and --to")
		os.Exit(2)
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "rekey:", err)
		os.Exit(1)
	}
	enc, fp, err := loadKeyrings(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "rekey:", err)
		os.Exit(1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	st, err := store.Open(ctx, cfg.DB.DSN)
	if err != nil {
		fmt.Fprintln(os.Stderr, "rekey:", err)
		os.Exit(1)
	}
	defer st.Close()
	if _, err := st.AssertSession(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "rekey:", err)
		os.Exit(1)
	}
	if err := st.ValidateSchema(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "rekey:", err)
		os.Exit(1)
	}
	svc := account.NewService(st, enc, fp, clock.System(), nil, account.Limits{})
	rep, err := svc.ReencryptAll(ctx, *from, *to, *batch, time.Now().UTC())
	if err != nil {
		fmt.Fprintln(os.Stderr, "rekey failed:", err)
		os.Exit(1)
	}
	fmt.Printf("scanned=%d changed=%d skipped=%d failed=%d\n", rep.Scanned, rep.Changed, rep.Skipped, rep.Failed)
	if rep.Failed > 0 {
		os.Exit(1)
	}
	remaining, err := st.CountSecretsByKeyID(ctx, *from)
	if err != nil {
		fmt.Fprintln(os.Stderr, "rekey verify failed:", err)
		os.Exit(1)
	}
	if remaining > 0 {
		fmt.Fprintf(os.Stderr, "rekey incomplete: %d secrets still encrypted with key_id %s\n", remaining, *from)
		os.Exit(1)
	}
}

func runServe(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	cfgPath := fs.String("config", "", "config path")
	_ = fs.Parse(args)
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "serve:", err)
		os.Exit(78)
	}
	logger := setupLogger(cfg)
	if cfg.HTTP.TLS.Enabled {
		if err := config.ValidateTLSFiles(cfg.HTTP.TLS); err != nil {
			logger.Error("tls validation failed", "error", err)
			os.Exit(78)
		}
	}
	enc, fp, err := loadKeyrings(cfg)
	if err != nil {
		logger.Error("load keyrings failed", "error", err)
		os.Exit(78)
	}
	fuyaoKey := strings.TrimSpace(cfg.Keys.FuyaoAPIKey)
	if fuyaoKey == "" {
		logger.Error("load fuyao key failed", "error", "empty keys.fuyao_api_key")
		os.Exit(78)
	}
	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	startupCtx, cancelStartup := context.WithTimeout(sigCtx, 20*time.Second)
	defer cancelStartup()
	st, err := store.OpenWithOptions(startupCtx, cfg.DB.DSN, store.Options{
		MaxOpen: cfg.DB.Pool.MaxOpen, MaxIdle: cfg.DB.Pool.MaxIdle,
		ConnMaxLifetime: cfg.DB.Pool.ConnMaxLifetime.D(), ConnMaxIdleTime: cfg.DB.Pool.ConnMaxIdleTime.D(),
		MaxAuditBytes: cfg.Audit.MaxBytes,
		TxTimeout:     cfg.DB.TxTimeout.D(),
	})
	if err != nil {
		logger.Error("open database failed", "error", err)
		os.Exit(1)
	}
	serverUUID, err := st.AssertSession(startupCtx)
	if err != nil {
		logger.Error("database session check failed", "error", err)
		os.Exit(1)
	}
	fileLock, err := acquireServeFileLock()
	if err != nil {
		logger.Error("serve file lock failed", "error", err)
		if errors.Is(err, errLockBusy) {
			os.Exit(75)
		}
		os.Exit(1)
	}
	defer fileLock.Release()
	// Acquire single-instance locks: flock + MySQL GET_LOCK.
	lockConn, err := st.DB().Conn(startupCtx)
	if err != nil {
		logger.Error("acquire lock connection failed", "error", err)
		os.Exit(1)
	}
	var lockDBName string
	if err := lockConn.QueryRowContext(startupCtx, "SELECT DATABASE()").Scan(&lockDBName); err != nil {
		logger.Error("lock database check failed", "error", err)
		os.Exit(1)
	}
	lockName := instanceLockName("pactum_serve:", serverUUID, lockDBName)
	var got string
	if err := lockConn.QueryRowContext(startupCtx, "SELECT CAST(GET_LOCK(?, 0) AS CHAR)", lockName).Scan(&got); err != nil || got != "1" {
		logger.Error("serve lock held by another instance", "error", err)
		os.Exit(75)
	}
	defer func() { _ = lockConn.Close() }()
	// Check migration lock absent after acquiring the serve lock.
	migLockName := instanceLockName("pactum_migrate:", serverUUID, lockDBName)
	var used string
	if err := lockConn.QueryRowContext(startupCtx, "SELECT IFNULL(CAST(IS_USED_LOCK(?) AS CHAR), '')", migLockName).Scan(&used); err != nil {
		logger.Error("check migration lock failed", "error", err)
		os.Exit(1)
	}
	if used != "" {
		logger.Error("migration is running; refusing to start")
		os.Exit(75)
	}
	if err := st.ValidateSchema(startupCtx); err != nil {
		logger.Error("schema validation failed", "error", err)
		os.Exit(78)
	}

	clk := clock.System()
	tdxCfg := tdx.Config{
		BaseURL: cfg.DataSources.TDX.BaseURL,
		Timeout: cfg.DataSources.TDX.Timeout.D(),
		Clock:   clk,
		Store:   st,
	}
	if len(cfg.DataSources.TDX.Addresses) > 0 {
		tdxCfg.Addresses = cfg.DataSources.TDX.Addresses
	} else if strings.TrimSpace(cfg.DataSources.TDX.BaseURL) == "" {
		tdxCfg.Seeds = tdx.DefaultServerSeeds()
	}
	tdxClient := tdx.New(tdxCfg)
	initCtx, cancelInit := context.WithTimeout(startupCtx, 5*time.Second)
	if err := tdxClient.Init(initCtx); err != nil {
		logger.Warn("tdx endpoint init failed", "error", err)
	}
	cancelInit()
	cancelStartup()
	fuyaoClient := market.NewFuyao(market.FuyaoConfig{BaseURL: cfg.DataSources.Fuyao.BaseURL, APIKey: fuyaoKey, Timeout: cfg.DataSources.Fuyao.Timeout.D()})
	factory, err := buildBrokerFactory(cfg, clk)
	if err != nil {
		logger.Error("build broker factory failed", "error", err)
		os.Exit(1)
	}
	limits := account.Limits{LoginFailThreshold: cfg.Engine.LoginFailThreshold, LoginHardLimit: cfg.Engine.LoginHardLimit, CooldownBase: cfg.Engine.LoginCooldownBase.D(), CooldownMax: cfg.Engine.LoginCooldownMax.D()}
	acctSvc := account.NewService(st, enc, fp, clk, factory, limits)
	eng := engine.New(st, acctSvc, tdxClient, fuyaoClient, clk, cfg.Engine, logger)
	rootCtx, rootCancel := context.WithCancel(context.Background())
	defer rootCancel()
	if err := eng.Start(rootCtx); err != nil {
		logger.Error("engine start failed", "error", err)
		os.Exit(78)
	}
	renewDone := startRenewLoop(rootCtx, acctSvc, st, logger, cfg.Engine.RenewInterval.D())
	apiSrv := api.NewServer(*cfg, eng, acctSvc, st, clk, logger)
	apiSrv.StartHealth(rootCtx)
	httpSrv := &http.Server{
		Addr:              cfg.HTTP.Listen,
		Handler:           apiSrv.Handler(),
		ReadHeaderTimeout: cfg.HTTP.Limits.ReadHeaderTimeout.D(),
		ReadTimeout:       cfg.HTTP.Limits.ReadTimeout.D(),
		WriteTimeout:      cfg.HTTP.Limits.WriteTimeout.D(),
		IdleTimeout:       cfg.HTTP.Limits.IdleTimeout.D(),
		MaxHeaderBytes:    cfg.HTTP.Limits.HeaderBytes,
	}
	if cfg.HTTP.TLS.Enabled {
		tlsCfg, terr := buildTLSConfig(cfg.HTTP.TLS)
		if terr != nil {
			logger.Error("build tls config failed", "error", terr)
			eng.Stop()
			_ = st.Close()
			os.Exit(78)
		}
		httpSrv.TLSConfig = tlsCfg
	}
	errCh := make(chan error, 1)
	go func() {
		var serveErr error
		if cfg.HTTP.TLS.Enabled {
			serveErr = httpSrv.ListenAndServeTLS(cfg.HTTP.TLS.CertFile, cfg.HTTP.TLS.KeyFile)
		} else {
			serveErr = httpSrv.ListenAndServe()
		}
		errCh <- serveErr
	}()
	// Verify the MySQL lock connection every 2s; loss of lock means we must stop serving.
	lockLost := make(chan error, 1)
	go func() {
		defer func() {
			if v := recover(); v != nil {
				lockLost <- fmt.Errorf("lock heartbeat panic: %T", v)
			}
		}()
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-rootCtx.Done():
				return
			case <-ticker.C:
				var held int
				qctx, qcancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
				err := lockConn.QueryRowContext(qctx, "SELECT IFNULL(IS_USED_LOCK(?) = CONNECTION_ID(), 0)", lockName).Scan(&held)
				qcancel()
				if err != nil || held != 1 {
					if err == nil {
						err = errors.New("serve lock connection lost")
					}
					select {
					case lockLost <- err:
					default:
					}
					return
				}
			}
		}
	}()
	logger.Info("pactum listening", "addr", cfg.HTTP.Listen, "tls", cfg.HTTP.TLS.Enabled)
	exitCode := 0
	abrupt := false
	select {
	case <-sigCtx.Done():
		logger.Info("shutdown signal received")
	case err := <-lockLost:
		logger.Error("serve lock lost; stopping immediately", "error", err)
		exitCode = 1
		abrupt = true
	case serveErr := <-errCh:
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			logger.Error("http server failed", "error", serveErr)
			exitCode = 1
			abrupt = true
		}
	}
	eng.SetReady(false)
	if abrupt {
		// Cancel workers and stop accepting requests immediately; never drain while
		// another instance may already hold the lock.
		rootCancel()
		_ = httpSrv.Close()
		eng.Stop()
		_ = st.Close()
		logger.Info("pactum stopped", "exit_code", exitCode)
		os.Exit(exitCode)
	}
	shutCtx, cancel := context.WithTimeout(context.Background(), cfg.Engine.ShutdownTimeout.D())
	defer cancel()
	if err := httpSrv.Shutdown(shutCtx); err != nil {
		logger.Warn("http shutdown incomplete; closing connections", "error", err)
		_ = httpSrv.Close()
		waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
		if werr := apiSrv.Wait(waitCtx); werr != nil {
			logger.Warn("http handlers did not finish before shutdown deadline", "error", werr)
		}
		waitCancel()
	}
	rootCancel()
	eng.Stop()
	renewCtx, renewCancel := context.WithTimeout(context.Background(), 5*time.Second)
	select {
	case <-renewDone:
	case <-renewCtx.Done():
		logger.Warn("renew loop did not stop before shutdown deadline")
	}
	renewCancel()
	_ = st.Close()
	logger.Info("pactum stopped", "exit_code", exitCode)
	if exitCode != 0 {
		os.Exit(exitCode)
	}
}

func startRenewLoop(ctx context.Context, acct *account.Service, st *store.Store, logger *slog.Logger, interval time.Duration) <-chan struct{} {
	done := make(chan struct{})
	if interval <= 0 {
		close(done)
		return done
	}
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				rows, err := st.ListStartupAccounts(ctx)
				if err != nil {
					if ctx.Err() == nil {
						logger.Warn("renew account list failed", "error", err)
					}
					continue
				}
				for _, row := range rows {
					if ctx.Err() != nil {
						return
					}
					if acct.State(row.AccountKey).Status != broker.SessionOnline {
						continue
					}
					if err := acct.RenewAccount(ctx, row.AccountKey); err != nil && ctx.Err() == nil {
						logger.Warn("account renewal failed", "account_key", row.AccountKey, "error", err)
					}
				}
			}
		}
	}()
	return done
}

func buildTLSConfig(c config.TLSConfig) (*tls.Config, error) {
	minVersion := uint16(tls.VersionTLS12)
	if c.MinVersion == "1.3" {
		minVersion = tls.VersionTLS13
	}
	cert, err := tls.LoadX509KeyPair(c.CertFile, c.KeyFile)
	if err != nil {
		return nil, err
	}
	cfg := &tls.Config{MinVersion: minVersion, Certificates: []tls.Certificate{cert}}
	if c.ClientCAFile != "" {
		pem, err := os.ReadFile(c.ClientCAFile)
		if err != nil {
			return nil, err
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("client_ca_file: no valid certificates")
		}
		cfg.ClientCAs = pool
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
	}
	return cfg, nil
}
