package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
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
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: pactum <serve|migrate|config check|caller|rekey> [flags]")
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
	enc, err := account.ReadKeyFile(cfg.Keys.EncryptionFile, "PACTUM_MASTER_KEY_", cfg.Mode, cfg.Keys.EncryptionDefaultKeyID)
	if err != nil {
		return nil, nil, err
	}
	fp, err := account.ReadKeyFile(cfg.Keys.FingerprintFile, "PACTUM_FINGERPRINT_KEY_", cfg.Mode, cfg.Keys.FingerprintDefaultKeyID)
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
	if _, err := config.ReadSecretFile(cfg.Keys.FuyaoAPIKeyFile); err != nil {
		fmt.Fprintln(os.Stderr, "config check failed: fuyao api key:", err)
		os.Exit(1)
	}
	if cfg.OCR.TokenFile != "" {
		if _, err := config.ReadSecretFile(cfg.OCR.TokenFile); err != nil {
			fmt.Fprintln(os.Stderr, "config check failed: ocr token:", err)
			os.Exit(1)
		}
	}
	if cfg.HTTP.TLS.Enabled {
		if _, err := tls.LoadX509KeyPair(cfg.HTTP.TLS.CertFile, cfg.HTTP.TLS.KeyFile); err != nil {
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
	enc, fp, err := loadKeyrings(cfg)
	if err != nil {
		logger.Error("load keyrings failed", "error", err)
		os.Exit(78)
	}
	fuyaoKey, err := config.ReadSecretFile(cfg.Keys.FuyaoAPIKeyFile)
	if err != nil {
		logger.Error("load fuyao key failed", "error", err)
		os.Exit(78)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	st, err := store.Open(ctx, cfg.DB.DSN)
	if err != nil {
		logger.Error("open database failed", "error", err)
		os.Exit(1)
	}
	defer st.Close()
	serverUUID, err := st.AssertSession(ctx)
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
	lockConn, err := st.DB().Conn(ctx)
	if err != nil {
		logger.Error("acquire lock connection failed", "error", err)
		os.Exit(1)
	}
	var lockDBName string
	if err := lockConn.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&lockDBName); err != nil {
		logger.Error("lock database check failed", "error", err)
		os.Exit(1)
	}
	lockName := instanceLockName("pactum_serve:", serverUUID, lockDBName)
	// Check migration lock absent.
	var migLockName string
	migLockName = instanceLockName("pactum_migrate:", serverUUID, lockDBName)
	var used string
	if err := lockConn.QueryRowContext(ctx, "SELECT IFNULL(CAST(IS_USED_LOCK(?) AS CHAR), '')", migLockName).Scan(&used); err != nil {
		logger.Error("check migration lock failed", "error", err)
		os.Exit(1)
	}
	if used != "" {
		logger.Error("migration is running; refusing to start")
		os.Exit(75)
	}
	var got string
	if err := lockConn.QueryRowContext(ctx, "SELECT CAST(GET_LOCK(?, 0) AS CHAR)", lockName).Scan(&got); err != nil || got != "1" {
		logger.Error("serve lock held by another instance", "error", err)
		os.Exit(75)
	}
	defer func() { _ = lockConn.Close() }()
	if err := st.ValidateSchema(ctx); err != nil {
		logger.Error("schema validation failed", "error", err)
		os.Exit(78)
	}

	clk := clock.System()
	tdxClient := tdx.New(tdx.Config{BaseURL: cfg.DataSources.TDX.BaseURL, Timeout: cfg.DataSources.TDX.Timeout.D(), Clock: clk})
	fuyaoClient := market.NewFuyao(market.FuyaoConfig{BaseURL: cfg.DataSources.Fuyao.BaseURL, APIKey: fuyaoKey, Timeout: cfg.DataSources.Fuyao.Timeout.D()})
	factory, err := buildBrokerFactory(cfg, clk)
	if err != nil {
		logger.Error("build broker factory failed", "error", err)
		os.Exit(1)
	}
	limits := account.Limits{LoginFailThreshold: cfg.Engine.LoginFailThreshold, LoginHardLimit: cfg.Engine.LoginHardLimit, CooldownBase: cfg.Engine.LoginCooldownBase.D(), CooldownMax: cfg.Engine.LoginCooldownMax.D()}
	acctSvc := account.NewService(st, enc, fp, clk, factory, limits)
	eng := engine.New(st, acctSvc, tdxClient, fuyaoClient, clk, cfg.Engine, logger)
	if err := eng.Start(ctx); err != nil {
		logger.Error("engine start failed", "error", err)
		os.Exit(1)
	}
	apiSrv := api.NewServer(*cfg, eng, acctSvc, st, clk, logger)
	apiSrv.StartHealth(ctx)
	httpSrv := &http.Server{
		Addr:              cfg.HTTP.Listen,
		Handler:           apiSrv.Handler(),
		ReadHeaderTimeout: cfg.HTTP.Limits.ReadHeaderTimeout.D(),
		ReadTimeout:       cfg.HTTP.Limits.ReadTimeout.D(),
		WriteTimeout:      cfg.HTTP.Limits.WriteTimeout.D(),
		IdleTimeout:       cfg.HTTP.Limits.IdleTimeout.D(),
		MaxHeaderBytes:    cfg.HTTP.Limits.HeaderBytes,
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
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				var held int
				if err := lockConn.QueryRowContext(context.Background(), "SELECT IFNULL(IS_USED_LOCK(?) = CONNECTION_ID(), 0)", lockName).Scan(&held); err != nil || held != 1 {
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
	select {
	case <-ctx.Done():
		logger.Info("shutdown signal received")
	case err := <-lockLost:
		logger.Error("serve lock lost; stopping", "error", err)
		exitCode = 1
	case serveErr := <-errCh:
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			logger.Error("http server failed", "error", serveErr)
			exitCode = 1
		}
	}
	eng.SetReady(false)
	shutCtx, cancel := context.WithTimeout(context.Background(), cfg.Engine.ShutdownTimeout.D())
	defer cancel()
	_ = httpSrv.Shutdown(shutCtx)
	eng.Stop()
	_ = st.Close()
	logger.Info("pactum stopped", "exit_code", exitCode)
	if exitCode != 0 {
		os.Exit(exitCode)
	}
}
