package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"gopkg.in/yaml.v3"
)

type Config struct {
	Mode        string            `yaml:"mode"`
	DB          DBConfig          `yaml:"db"`
	Keys        KeysConfig        `yaml:"keys"`
	HTTP        HTTPConfig        `yaml:"http"`
	Engine      EngineConfig      `yaml:"engine"`
	Brokers     BrokersConfig     `yaml:"brokers"`
	DataSources DataSourcesConfig `yaml:"data_sources"`
	OCR         OCRConfig         `yaml:"ocr"`
	Audit       AuditConfig       `yaml:"audit"`
	Log         LogConfig         `yaml:"log"`
}

type DBConfig struct {
	DSN                  string     `yaml:"dsn"`
	MigrateDSN           string     `yaml:"migrate_dsn"`
	AllowPlaintextRemote bool       `yaml:"allow_plaintext_remote"`
	TxTimeout            Duration   `yaml:"tx_timeout"`
	Pool                 PoolConfig `yaml:"pool"`
}

type PoolConfig struct {
	MaxOpen         int      `yaml:"max_open"`
	MaxIdle         int      `yaml:"max_idle"`
	ConnMaxLifetime Duration `yaml:"conn_max_lifetime"`
	ConnMaxIdleTime Duration `yaml:"conn_max_idle_time"`
}

type KeysConfig struct {
	EncryptionFile          string `yaml:"encryption_file"`
	FingerprintFile         string `yaml:"fingerprint_file"`
	EncryptionDefaultKeyID  string `yaml:"encryption_default_key_id"`
	FingerprintDefaultKeyID string `yaml:"fingerprint_default_key_id"`
	FuyaoAPIKeyFile         string `yaml:"fuyao_api_key_file"`
}

type HTTPConfig struct {
	Listen         string          `yaml:"listen"`
	TLS            TLSConfig       `yaml:"tls"`
	TrustedProxies []string        `yaml:"trusted_proxies"`
	Limits         LimitsConfig    `yaml:"limits"`
	RouteTimeouts  RouteTimeouts   `yaml:"route_timeouts"`
	RateLimit      RateLimitConfig `yaml:"rate_limit"`
}

type TLSConfig struct {
	Enabled      bool   `yaml:"enabled"`
	CertFile     string `yaml:"cert_file"`
	KeyFile      string `yaml:"key_file"`
	MinVersion   string `yaml:"min_version"`
	ClientCAFile string `yaml:"client_ca_file"`
}

type LimitsConfig struct {
	BodyBytes         int64    `yaml:"body_bytes"`
	HeaderBytes       int      `yaml:"header_bytes"`
	ReadHeaderTimeout Duration `yaml:"read_header_timeout"`
	ReadTimeout       Duration `yaml:"read_timeout"`
	WriteTimeout      Duration `yaml:"write_timeout"`
	IdleTimeout       Duration `yaml:"idle_timeout"`
}

type RouteTimeouts struct {
	Default Duration `yaml:"default"`
	Login   Duration `yaml:"login"`
	Signal  Duration `yaml:"signal"`
}

type RateLimitConfig struct {
	CallerPerMinute int      `yaml:"caller_per_minute"`
	CallerBurst     int      `yaml:"caller_burst"`
	EventsPerMinute int      `yaml:"events_per_minute"`
	EventsBurst     int      `yaml:"events_burst"`
	LoginPerMinute  int      `yaml:"login_per_minute"`
	LoginBurst      int      `yaml:"login_burst"`
	TableCapacity   int      `yaml:"table_capacity"`
	TableIdleTTL    Duration `yaml:"table_idle_ttl"`
	IPPerMinute     int      `yaml:"ip_per_minute"`
	IPBurst         int      `yaml:"ip_burst"`
}

type EngineConfig struct {
	SubmitTimeout        Duration `yaml:"submit_timeout"`
	ScanInterval         Duration `yaml:"scan_interval"`
	UnknownPollInterval  Duration `yaml:"unknown_poll_interval"`
	OrderPollInterval    Duration `yaml:"order_poll_interval"`
	PendingSubmitTimeout Duration `yaml:"pending_submit_timeout"`
	CalendarRefreshAt    string   `yaml:"calendar_refresh_at"`
	CalendarRetry        Duration `yaml:"calendar_retry"`
	RenewInterval        Duration `yaml:"renew_interval"`
	LoginFailThreshold   int      `yaml:"login_fail_threshold"`
	LoginHardLimit       int      `yaml:"login_hard_limit"`
	LoginCooldownBase    Duration `yaml:"login_cooldown_base"`
	LoginCooldownMax     Duration `yaml:"login_cooldown_max"`
	ShutdownTimeout      Duration `yaml:"shutdown_timeout"`
	CancelRetryCooldown  Duration `yaml:"cancel_retry_cooldown"`
	WorkerCount          int      `yaml:"worker_count"`
}

type BrokersConfig struct {
	EMTL      BrokerEndpointConfig `yaml:"emtl"`
	Miaoxiang BrokerEndpointConfig `yaml:"miaoxiang"`
}

type BrokerEndpointConfig struct {
	BaseURL string   `yaml:"base_url"`
	Timeout Duration `yaml:"timeout"`
}

type DataSourcesConfig struct {
	TDX   TDXConfig   `yaml:"tdx"`
	Fuyao FuyaoConfig `yaml:"fuyao"`
}

type TDXConfig struct {
	BaseURL string   `yaml:"base_url"`
	Timeout Duration `yaml:"timeout"`
}

type FuyaoConfig struct {
	BaseURL string   `yaml:"base_url"`
	Timeout Duration `yaml:"timeout"`
}

type OCRConfig struct {
	Mode        string   `yaml:"mode"`
	Socket      string   `yaml:"socket"`
	URL         string   `yaml:"url"`
	Timeout     Duration `yaml:"timeout"`
	TokenFile   string   `yaml:"token_file"`
	MaxInflight int      `yaml:"max_inflight"`
}

type AuditConfig struct {
	MaxBytes int `yaml:"max_bytes"`
}

type LogConfig struct {
	Level  string `yaml:"level"`
	Format string `yaml:"format"`
}

// Duration decodes YAML duration strings like "5s", "2m".
type Duration time.Duration

func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	var s string
	if err := node.Decode(&s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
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
		Keys: KeysConfig{
			EncryptionFile:  "/etc/pactum/keys/master.keys",
			FingerprintFile: "/etc/pactum/keys/fingerprint.keys",
			FuyaoAPIKeyFile: "/etc/pactum/keys/fuyao.key",
		},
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
			Miaoxiang: BrokerEndpointConfig{BaseURL: "https://mkapi2.dfcfs.com/finskillshub", Timeout: Duration(10 * time.Second)},
		},
		DataSources: DataSourcesConfig{
			TDX:   TDXConfig{Timeout: Duration(5 * time.Second)},
			Fuyao: FuyaoConfig{BaseURL: "https://fuyao.example", Timeout: Duration(10 * time.Second)},
		},
		OCR:   OCRConfig{Mode: "off", Timeout: Duration(3 * time.Second), MaxInflight: 2},
		Audit: AuditConfig{MaxBytes: 16 * 1024},
		Log:   LogConfig{Level: "info", Format: "json"},
	}
}

// Load reads strict YAML, applies environment overrides in allowlist, and validates.
func Load(path string) (*Config, error) {
	if path == "" {
		path = os.Getenv("PACTUM_CONFIG")
	}
	if path == "" {
		path = "/etc/pactum/config.yaml"
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if st, err := os.Stat(path); err == nil {
		if st.Mode().Perm()&^0o640 != 0 {
			return nil, fmt.Errorf("config file %s permissions must be <=0640", path)
		}
	}
	cfg := Default()
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil {
		return nil, fmt.Errorf("decode config: %w", err)
	}
	var trailing yaml.Node
	if err := dec.Decode(&trailing); err != io.EOF {
		if err == nil {
			return nil, errors.New("decode config: trailing YAML document")
		}
		return nil, fmt.Errorf("decode config: %w", err)
	}
	if v := os.Getenv("PACTUM_LOG_LEVEL"); v != "" {
		cfg.Log.Level = v
	}
	if v := os.Getenv("PACTUM_MASTER_KEYS_FILE"); v != "" {
		cfg.Keys.EncryptionFile = v
	}
	if v := os.Getenv("PACTUM_FINGERPRINT_KEYS_FILE"); v != "" {
		cfg.Keys.FingerprintFile = v
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) Validate() error {
	if c.Mode != "prod" && c.Mode != "dev" {
		return errors.New("mode must be prod or dev")
	}
	if c.Mode == "prod" {
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "PACTUM_MASTER_KEY_") {
				return errors.New("PACTUM_MASTER_KEY_* is only allowed in dev mode")
			}
		}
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
	if c.Keys.EncryptionFile == "" || c.Keys.FingerprintFile == "" {
		return errors.New("keys files required")
	}
	if c.Keys.EncryptionDefaultKeyID == "" || c.Keys.FingerprintDefaultKeyID == "" {
		return errors.New("keys.encryption_default_key_id and keys.fingerprint_default_key_id are required")
	}
	if c.Keys.FuyaoAPIKeyFile == "" {
		return errors.New("keys.fuyao_api_key_file required")
	}
	if c.HTTP.Listen == "" {
		return errors.New("http.listen required")
	}
	if !isLoopbackListen(c.HTTP.Listen) && !c.HTTP.TLS.Enabled {
		return errors.New("non-loopback http.listen requires TLS")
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
	if c.HTTP.RateLimit.CallerPerMinute <= 0 || c.HTTP.RateLimit.CallerBurst <= 0 || c.HTTP.RateLimit.TableCapacity <= 0 {
		return errors.New("invalid rate limit settings")
	}
	if c.Engine.SubmitTimeout.D() <= 0 || c.Engine.OrderPollInterval.D() <= 0 || c.Engine.ScanInterval.D() <= 0 {
		return errors.New("invalid engine intervals")
	}
	if c.Engine.LoginFailThreshold <= 0 || c.Engine.LoginHardLimit < c.Engine.LoginFailThreshold {
		return errors.New("invalid login budget thresholds")
	}
	if c.Engine.ShutdownTimeout.D() <= 0 || c.Engine.ShutdownTimeout.D() > 140*time.Second {
		return errors.New("engine.shutdown_timeout must be in (0, 140s]")
	}
	if _, err := time.Parse("15:04", c.Engine.CalendarRefreshAt); err != nil || len(c.Engine.CalendarRefreshAt) != 5 {
		return errors.New("engine.calendar_refresh_at must be HH:MM")
	}
	if c.OCR.Mode != "off" && c.OCR.Mode != "unix" && c.OCR.Mode != "http" {
		return errors.New("ocr.mode must be off, unix, or http")
	}
	if c.OCR.Mode == "unix" && c.OCR.Socket == "" {
		return errors.New("ocr.socket required for unix mode")
	}
	if c.OCR.Mode == "http" && c.OCR.URL == "" {
		return errors.New("ocr.url required for http mode")
	}
	if c.OCR.Timeout.D() < time.Second || c.OCR.Timeout.D() > 5*time.Second {
		return errors.New("ocr.timeout must be 1s..5s")
	}
	if c.OCR.MaxInflight < 1 || c.OCR.MaxInflight > 4 {
		return errors.New("ocr.max_inflight must be 1..4")
	}
	if c.Audit.MaxBytes <= 0 || c.Audit.MaxBytes > 1<<20 {
		return errors.New("audit.max_bytes out of range")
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
