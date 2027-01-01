package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/pelletier/go-toml/v2"

	"github.com/zsmatrix62/rs-pactum/internal/agecfg"
)

type Config struct {
	Mode        string            `toml:"mode"`
	DB          DBConfig          `toml:"db"`
	Keys        KeysConfig        `toml:"keys"`
	HTTP        HTTPConfig        `toml:"http"`
	Engine      EngineConfig      `toml:"engine"`
	Brokers     BrokersConfig     `toml:"brokers"`
	DataSources DataSourcesConfig `toml:"data_sources"`
	OCR         OCRConfig         `toml:"ocr"`
	Audit       AuditConfig       `toml:"audit"`
	Log         LogConfig         `toml:"log"`
}

type DBConfig struct {
	DSN                  string     `toml:"dsn"`
	MigrateDSN           string     `toml:"migrate_dsn"`
	AllowPlaintextRemote bool       `toml:"allow_plaintext_remote"`
	TxTimeout            Duration   `toml:"tx_timeout"`
	Pool                 PoolConfig `toml:"pool"`
}

type PoolConfig struct {
	MaxOpen         int      `toml:"max_open"`
	MaxIdle         int      `toml:"max_idle"`
	ConnMaxLifetime Duration `toml:"conn_max_lifetime"`
	ConnMaxIdleTime Duration `toml:"conn_max_idle_time"`
}

type KeysConfig struct {
	Encryption              map[string]string `toml:"encryption"`
	Fingerprint             map[string]string `toml:"fingerprint"`
	EncryptionDefaultKeyID  string            `toml:"encryption_default_key_id"`
	FingerprintDefaultKeyID string            `toml:"fingerprint_default_key_id"`
	FuyaoAPIKey             string            `toml:"fuyao_api_key"`
}

type HTTPConfig struct {
	Listen                  string          `toml:"listen"`
	AllowPlaintextContainer bool            `toml:"allow_plaintext_container"`
	TLS                     TLSConfig       `toml:"tls"`
	TrustedProxies          []string        `toml:"trusted_proxies"`
	Limits                  LimitsConfig    `toml:"limits"`
	RouteTimeouts           RouteTimeouts   `toml:"route_timeouts"`
	RateLimit               RateLimitConfig `toml:"rate_limit"`
}

type TLSConfig struct {
	Enabled      bool   `toml:"enabled"`
	CertFile     string `toml:"cert_file"`
	KeyFile      string `toml:"key_file"`
	MinVersion   string `toml:"min_version"`
	ClientCAFile string `toml:"client_ca_file"`
}

type LimitsConfig struct {
	BodyBytes         int64    `toml:"body_bytes"`
	HeaderBytes       int      `toml:"header_bytes"`
	ReadHeaderTimeout Duration `toml:"read_header_timeout"`
	ReadTimeout       Duration `toml:"read_timeout"`
	WriteTimeout      Duration `toml:"write_timeout"`
	IdleTimeout       Duration `toml:"idle_timeout"`
}

type RouteTimeouts struct {
	Default Duration `toml:"default"`
	Login   Duration `toml:"login"`
	Signal  Duration `toml:"signal"`
}

type RateLimitConfig struct {
	CallerPerMinute int      `toml:"caller_per_minute"`
	CallerBurst     int      `toml:"caller_burst"`
	EventsPerMinute int      `toml:"events_per_minute"`
	EventsBurst     int      `toml:"events_burst"`
	LoginPerMinute  int      `toml:"login_per_minute"`
	LoginBurst      int      `toml:"login_burst"`
	TableCapacity   int      `toml:"table_capacity"`
	TableIdleTTL    Duration `toml:"table_idle_ttl"`
	IPPerMinute     int      `toml:"ip_per_minute"`
	IPBurst         int      `toml:"ip_burst"`
}

type EngineConfig struct {
	SubmitTimeout        Duration `toml:"submit_timeout"`
	ScanInterval         Duration `toml:"scan_interval"`
	UnknownPollInterval  Duration `toml:"unknown_poll_interval"`
	OrderPollInterval    Duration `toml:"order_poll_interval"`
	PendingSubmitTimeout Duration `toml:"pending_submit_timeout"`
	CalendarRefreshAt    string   `toml:"calendar_refresh_at"`
	CalendarRetry        Duration `toml:"calendar_retry"`
	RenewInterval        Duration `toml:"renew_interval"`
	LoginFailThreshold   int      `toml:"login_fail_threshold"`
	LoginHardLimit       int      `toml:"login_hard_limit"`
	LoginCooldownBase    Duration `toml:"login_cooldown_base"`
	LoginCooldownMax     Duration `toml:"login_cooldown_max"`
	ShutdownTimeout      Duration `toml:"shutdown_timeout"`
	CancelRetryCooldown  Duration `toml:"cancel_retry_cooldown"`
	WorkerCount          int      `toml:"worker_count"`
}

type BrokersConfig struct {
	EMTL      BrokerEndpointConfig `toml:"emtl"`
	Miaoxiang BrokerEndpointConfig `toml:"miaoxiang"`
}

type BrokerEndpointConfig struct {
	BaseURL string   `toml:"base_url"`
	Timeout Duration `toml:"timeout"`
}

type DataSourcesConfig struct {
	TDX   TDXConfig   `toml:"tdx"`
	Fuyao FuyaoConfig `toml:"fuyao"`
}

type TDXConfig struct {
	Addresses []string `toml:"addresses"`
	BaseURL   string   `toml:"base_url"`
	Timeout   Duration `toml:"timeout"`
}

type FuyaoConfig struct {
	BaseURL string   `toml:"base_url"`
	Timeout Duration `toml:"timeout"`
}

type OCRConfig struct {
	Mode    string   `toml:"mode"`
	Timeout Duration `toml:"timeout"`
}

type AuditConfig struct {
	MaxBytes int `toml:"max_bytes"`
}

type LogConfig struct {
	Level  string `toml:"level"`
	Format string `toml:"format"`
}

// Duration decodes TOML duration strings like "5s", "2m".
type Duration time.Duration

func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

func (d Duration) D() time.Duration { return time.Duration(d) }

func Default() *Config {
	return &Config{
		Mode: "prod",
		DB: DBConfig{
			TxTimeout: Duration(10 * time.Second),
			Pool:      PoolConfig{MaxOpen: 20, MaxIdle: 10, ConnMaxLifetime: Duration(5 * time.Minute), ConnMaxIdleTime: Duration(time.Minute)},
		},
		Keys: KeysConfig{},
		HTTP: HTTPConfig{
			Listen:        "127.0.0.1:8080",
			TLS:           TLSConfig{MinVersion: "1.2"},
			Limits:        LimitsConfig{BodyBytes: 1 << 20, HeaderBytes: 64 << 10, ReadHeaderTimeout: Duration(10 * time.Second), ReadTimeout: Duration(15 * time.Second), WriteTimeout: Duration(90 * time.Second), IdleTimeout: Duration(60 * time.Second)},
			RouteTimeouts: RouteTimeouts{Default: Duration(15 * time.Second), Login: Duration(60 * time.Second), Signal: Duration(30 * time.Second)},
			RateLimit:     RateLimitConfig{CallerPerMinute: 60, CallerBurst: 20, EventsPerMinute: 600, EventsBurst: 100, LoginPerMinute: 20, LoginBurst: 5, TableCapacity: 10000, TableIdleTTL: Duration(15 * time.Minute), IPPerMinute: 600, IPBurst: 120},
		},
		Engine: EngineConfig{
			SubmitTimeout: Duration(20 * time.Second), ScanInterval: Duration(5 * time.Second), UnknownPollInterval: Duration(15 * time.Second),
			OrderPollInterval: Duration(time.Second), PendingSubmitTimeout: Duration(60 * time.Second), CalendarRefreshAt: "08:30", CalendarRetry: Duration(5 * time.Minute),
			RenewInterval: Duration(7200 * time.Second), LoginFailThreshold: 5, LoginHardLimit: 20, LoginCooldownBase: Duration(time.Minute), LoginCooldownMax: Duration(15 * time.Minute),
			ShutdownTimeout: Duration(120 * time.Second), CancelRetryCooldown: Duration(30 * time.Second), WorkerCount: 4,
		},
		Brokers: BrokersConfig{
			EMTL:      BrokerEndpointConfig{BaseURL: "", Timeout: Duration(30 * time.Second)},
			Miaoxiang: BrokerEndpointConfig{BaseURL: "https://mkapi2.dfcfs.com/finskillshub", Timeout: Duration(15 * time.Second)},
		},
		DataSources: DataSourcesConfig{
			TDX:   TDXConfig{Timeout: Duration(5 * time.Second)},
			Fuyao: FuyaoConfig{BaseURL: "", Timeout: Duration(10 * time.Second)},
		},
		OCR:   OCRConfig{Mode: "off", Timeout: Duration(3 * time.Second)},
		Audit: AuditConfig{MaxBytes: 16 * 1024},
		Log:   LogConfig{Level: "info", Format: "json"},
	}
}

const defaultConfigPath = "/etc/pactum/pactum.toml.age"

// Load reads one strict TOML config document from path, or from
// /etc/pactum/pactum.toml.age when path is empty. Age-encrypted files are
// decrypted in memory using the default identity search path.
func Load(path string) (*Config, error) {
	return loadConfig(path, "")
}

// LoadWithAgeIdentity is like Load but explicitly selects the age identity
// file used to decrypt an encrypted config.
func LoadWithAgeIdentity(path, identityPath string) (*Config, error) {
	return loadConfig(path, identityPath)
}

func loadConfig(path, identityPath string) (*Config, error) {
	loadPath := path
	if loadPath == "" {
		loadPath = defaultConfigPath
	}
	raw, err := readConfigFile(loadPath)
	if err != nil {
		return nil, err
	}
	if agecfg.IsEncrypted(raw) {
		identity, idErr := resolveAgeIdentity(identityPath)
		if idErr != nil {
			return nil, fmt.Errorf("config is age-encrypted: %w", idErr)
		}
		plain, decErr := agecfg.Decrypt(raw, identity)
		if decErr != nil {
			return nil, fmt.Errorf("decrypt config: %w", decErr)
		}
		raw = plain
		defer clear(raw)
	}
	cfg := Default()
	dec := toml.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(cfg); err != nil {
		return nil, fmt.Errorf("decode config: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func resolveAgeIdentity(identityPath string) (string, error) {
	if identityPath != "" {
		return agecfg.ReadIdentityFile(identityPath)
	}
	var candidates []string
	if dir := strings.TrimSpace(os.Getenv("CREDENTIALS_DIRECTORY")); dir != "" {
		candidates = append(candidates, filepath.Join(dir, "pactum_age_key"))
	}
	candidates = append(candidates, "/run/secrets/pactum_age_key")
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		candidates = append(candidates, filepath.Join(home, ".config", "pactum", "age", "active.key"))
	}
	for _, p := range candidates {
		id, err := agecfg.ReadIdentityFile(p)
		if err == nil {
			return id, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("read age identity %s: %w", p, err)
		}
	}
	return "", fmt.Errorf("age identity not found (checked %s)", strings.Join(candidates, ", "))
}

func openNoFollow(path string) (*os.File, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("config file %s must not be a symlink: %w", path, err)
		}
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}

func readConfigFile(path string) ([]byte, error) {
	f, err := openNoFollow(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("config file %s must be a regular file", path)
	}
	head := make([]byte, 128)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, err
	}
	if n == 0 {
		return nil, fmt.Errorf("config file %s is empty", path)
	}
	perm := st.Mode().Perm()
	if agecfg.IsEncrypted(head[:n]) {
		if perm&^0o644 != 0 {
			return nil, fmt.Errorf("encrypted config file %s permissions must be <=0644", path)
		}
	} else if perm&^0o640 != 0 {
		return nil, fmt.Errorf("config file %s permissions must be <=0640", path)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("config file %s is empty", path)
	}
	return raw, nil
}

func (c *Config) Validate() error {
	if c.Mode != "prod" && c.Mode != "dev" {
		return errors.New("mode must be prod or dev")
	}
	if strings.TrimSpace(c.DB.DSN) == "" {
		return errors.New("db.dsn is required")
	}
	if err := validateMySQLDSN(c.DB.DSN, c.DB.AllowPlaintextRemote); err != nil {
		return fmt.Errorf("db.dsn: %w", err)
	}
	if c.DB.MigrateDSN != "" {
		if err := validateMySQLDSN(c.DB.MigrateDSN, c.DB.AllowPlaintextRemote); err != nil {
			return fmt.Errorf("db.migrate_dsn: %w", err)
		}
	}
	if c.DB.TxTimeout.D() <= 0 || c.DB.TxTimeout.D() > 60*time.Second {
		return errors.New("db.tx_timeout must be in (0, 60s]")
	}
	if c.DB.Pool.MaxOpen <= 0 || c.DB.Pool.MaxIdle < 0 || c.DB.Pool.MaxIdle > c.DB.Pool.MaxOpen {
		return errors.New("invalid db.pool settings")
	}
	if len(c.Keys.Encryption) == 0 || len(c.Keys.Fingerprint) == 0 {
		return errors.New("keys.encryption and keys.fingerprint keyrings are required")
	}
	if c.Keys.EncryptionDefaultKeyID == "" || c.Keys.FingerprintDefaultKeyID == "" {
		return errors.New("keys.encryption_default_key_id and keys.fingerprint_default_key_id are required")
	}
	if strings.TrimSpace(c.Keys.FuyaoAPIKey) == "" {
		return errors.New("keys.fuyao_api_key required")
	}
	if c.HTTP.Listen == "" {
		return errors.New("http.listen required")
	}
	if !isLoopbackListen(c.HTTP.Listen) && !c.HTTP.TLS.Enabled && !c.HTTP.AllowPlaintextContainer {
		return errors.New("non-loopback http.listen requires TLS or http.allow_plaintext_container=true")
	}
	if c.HTTP.TLS.Enabled {
		if c.HTTP.TLS.CertFile == "" || c.HTTP.TLS.KeyFile == "" {
			return errors.New("http.tls cert_file and key_file required")
		}
		if c.HTTP.TLS.MinVersion != "1.2" && c.HTTP.TLS.MinVersion != "1.3" {
			return errors.New("http.tls.min_version must be 1.2 or 1.3")
		}
	}
	for _, cidr := range c.HTTP.TrustedProxies {
		if _, _, err := net.ParseCIDR(cidr); err != nil {
			return fmt.Errorf("invalid trusted proxy CIDR %q", cidr)
		}
	}
	if c.HTTP.Limits.BodyBytes <= 0 || c.HTTP.Limits.BodyBytes > 64<<20 {
		return errors.New("http.limits.body_bytes out of range")
	}
	if err := validateRouteTimeouts(c.HTTP.RouteTimeouts); err != nil {
		return err
	}
	if err := validateRateLimit(c.HTTP.RateLimit); err != nil {
		return err
	}
	if err := validateFuyaoBaseURL(c.DataSources.Fuyao.BaseURL); err != nil {
		return err
	}
	if c.Engine.SubmitTimeout.D() <= 0 || c.Engine.OrderPollInterval.D() <= 0 || c.Engine.ScanInterval.D() <= 0 {
		return errors.New("invalid engine intervals")
	}
	if c.Engine.LoginFailThreshold <= 0 || c.Engine.LoginHardLimit < c.Engine.LoginFailThreshold {
		return errors.New("invalid login budget thresholds")
	}
	if c.Engine.RenewInterval.D() <= 0 {
		return errors.New("engine.renew_interval must be positive")
	}
	if c.Engine.WorkerCount <= 0 {
		return errors.New("engine.worker_count must be positive")
	}
	if c.Engine.ShutdownTimeout.D() <= 0 || c.Engine.ShutdownTimeout.D() > 140*time.Second {
		return errors.New("engine.shutdown_timeout must be in (0, 140s]")
	}
	if _, err := time.Parse("15:04", c.Engine.CalendarRefreshAt); err != nil || len(c.Engine.CalendarRefreshAt) != 5 {
		return errors.New("engine.calendar_refresh_at must be HH:MM")
	}
	if c.OCR.Mode != "off" && c.OCR.Mode != "internal" {
		return errors.New("ocr.mode must be off or internal")
	}
	if c.OCR.Timeout.D() < time.Second || c.OCR.Timeout.D() > 5*time.Second {
		return errors.New("ocr.timeout must be 1s..5s")
	}
	if c.Audit.MaxBytes <= 0 || c.Audit.MaxBytes > 1<<20 {
		return errors.New("audit.max_bytes out of range")
	}
	return nil
}

func validateRouteTimeouts(rt RouteTimeouts) error {
	fields := []struct {
		name string
		d    Duration
	}{
		{"default", rt.Default},
		{"login", rt.Login},
		{"signal", rt.Signal},
	}
	for _, f := range fields {
		if f.d.D() <= 0 || f.d.D() > 300*time.Second {
			return fmt.Errorf("http.route_timeouts.%s must be in (0, 300s]", f.name)
		}
	}
	return nil
}

func validateRateLimit(r RateLimitConfig) error {
	fields := []struct {
		name  string
		value int
	}{
		{"caller_per_minute", r.CallerPerMinute},
		{"caller_burst", r.CallerBurst},
		{"events_per_minute", r.EventsPerMinute},
		{"events_burst", r.EventsBurst},
		{"login_per_minute", r.LoginPerMinute},
		{"login_burst", r.LoginBurst},
		{"ip_per_minute", r.IPPerMinute},
		{"ip_burst", r.IPBurst},
		{"table_capacity", r.TableCapacity},
	}
	for _, f := range fields {
		if f.value <= 0 || f.value > 1_000_000 {
			return fmt.Errorf("http.rate_limit.%s must be in (0, 1000000]", f.name)
		}
	}
	if r.TableIdleTTL.D() <= 0 || r.TableIdleTTL.D() > 24*time.Hour {
		return errors.New("http.rate_limit.table_idle_ttl must be in (0, 24h]")
	}
	return nil
}

func validateFuyaoBaseURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return errors.New("data_sources.fuyao.base_url is required")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("data_sources.fuyao.base_url must be an http(s) URL")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "fuyao.example" {
		return errors.New("data_sources.fuyao.base_url must not use placeholder host fuyao.example")
	}
	return nil
}

func validateMySQLDSN(dsn string, allowPlaintextRemote bool) error {
	mc, err := mysql.ParseDSN(dsn)
	if err != nil {
		return err
	}
	if !mc.ParseTime || mc.Loc != time.UTC || !mc.ClientFoundRows {
		return errors.New("must include parseTime=true&loc=UTC&clientFoundRows=true")
	}
	if mc.MultiStatements {
		return errors.New("multiStatements must be disabled")
	}
	switch strings.ToLower(mc.TLSConfig) {
	case "skip-verify", "false", "preferred":
		return errors.New("tls mode must verify certificates (true or custom); skip-verify/false/preferred are rejected")
	}
	if !isLoopbackMySQL(mc) && mc.TLSConfig == "" && !allowPlaintextRemote {
		return errors.New("cross-host MySQL requires verified TLS (tls=true or custom); set db.allow_plaintext_remote only for an explicitly audited controlled environment")
	}
	return nil
}

func isLoopbackMySQL(mc *mysql.Config) bool {
	if strings.EqualFold(mc.Net, "unix") {
		return true
	}
	host := mc.Addr
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if host == "" || strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isLoopbackListen(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (c *Config) RequireMigrateDSN() error {
	if strings.TrimSpace(c.DB.MigrateDSN) == "" {
		return errors.New("db.migrate_dsn required")
	}
	return nil
}
