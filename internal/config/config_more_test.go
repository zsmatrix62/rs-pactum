package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestConfigPermissionsTrailingAndCalendarTime(t *testing.T) {
	p := writeConfig(t, minimalTOML())
	if err := os.Chmod(p, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p); err != nil {
		t.Fatalf("0640 config should be accepted: %v", err)
	}
	if err := os.Chmod(p, 0o660); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p); err == nil {
		t.Fatal("0660 config must be rejected")
	}
	trailing := writeConfig(t, minimalTOML()+"\n---\nmode = \"dev\"\n")
	if _, err := Load(trailing); err == nil {
		t.Fatal("invalid trailing TOML must be rejected")
	}
	badCal := writeConfig(t, minimalTOML()+"\n[engine]\ncalendar_refresh_at = \"25:99\"\n")
	if _, err := Load(badCal); err == nil {
		t.Fatal("invalid calendar_refresh_at must be rejected")
	}
}

func TestValidateMySQLDSNTLSModes(t *testing.T) {
	remote := "u:p@tcp(mysql.example.com:3306)/d?parseTime=true&loc=UTC&clientFoundRows=true"
	if err := validateMySQLDSN(remote, false); err == nil {
		t.Fatal("cross-host plaintext DSN must be rejected by default")
	}
	if err := validateMySQLDSN(remote+"&tls=true", false); err != nil {
		t.Fatalf("cross-host verified TLS should pass: %v", err)
	}
	if err := validateMySQLDSN(remote, true); err != nil {
		t.Fatalf("explicitly allowed plaintext remote should pass: %v", err)
	}
	base := "u:p@tcp(127.0.0.1:3306)/d?parseTime=true&loc=UTC&clientFoundRows=true"
	if err := validateMySQLDSN(base, false); err != nil {
		t.Fatalf("base dsn should pass: %v", err)
	}
	if err := validateMySQLDSN(base+"&tls=true", false); err != nil {
		t.Fatalf("tls=true should pass: %v", err)
	}
	for _, mode := range []string{"skip-verify", "false", "preferred"} {
		if err := validateMySQLDSN(base+"&tls="+mode, false); err == nil {
			t.Fatalf("tls=%s must be rejected", mode)
		}
	}
}

func TestConfigValidationBounds(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
	}{
		{"route default zero", func(c *Config) { c.HTTP.RouteTimeouts.Default = 0 }},
		{"route login zero", func(c *Config) { c.HTTP.RouteTimeouts.Login = 0 }},
		{"route signal zero", func(c *Config) { c.HTTP.RouteTimeouts.Signal = 0 }},
		{"route default too long", func(c *Config) { c.HTTP.RouteTimeouts.Default = Duration(301 * time.Second) }},
		{"caller per minute zero", func(c *Config) { c.HTTP.RateLimit.CallerPerMinute = 0 }},
		{"caller burst zero", func(c *Config) { c.HTTP.RateLimit.CallerBurst = 0 }},
		{"events per minute zero", func(c *Config) { c.HTTP.RateLimit.EventsPerMinute = 0 }},
		{"events burst zero", func(c *Config) { c.HTTP.RateLimit.EventsBurst = 0 }},
		{"login per minute zero", func(c *Config) { c.HTTP.RateLimit.LoginPerMinute = 0 }},
		{"login burst zero", func(c *Config) { c.HTTP.RateLimit.LoginBurst = 0 }},
		{"ip per minute zero", func(c *Config) { c.HTTP.RateLimit.IPPerMinute = 0 }},
		{"ip burst zero", func(c *Config) { c.HTTP.RateLimit.IPBurst = 0 }},
		{"table capacity zero", func(c *Config) { c.HTTP.RateLimit.TableCapacity = 0 }},
		{"table capacity huge", func(c *Config) { c.HTTP.RateLimit.TableCapacity = 1_000_001 }},
		{"table idle ttl zero", func(c *Config) { c.HTTP.RateLimit.TableIdleTTL = 0 }},
		{"table idle ttl huge", func(c *Config) { c.HTTP.RateLimit.TableIdleTTL = Duration(25 * time.Hour) }},
		{"worker count zero", func(c *Config) { c.Engine.WorkerCount = 0 }},
		{"worker count negative", func(c *Config) { c.Engine.WorkerCount = -1 }},
		{"renew interval zero", func(c *Config) { c.Engine.RenewInterval = 0 }},
		{"renew interval negative", func(c *Config) { c.Engine.RenewInterval = Duration(-time.Second) }},
		{"fuyao base empty", func(c *Config) { c.DataSources.Fuyao.BaseURL = "" }},
		{"fuyao placeholder", func(c *Config) { c.DataSources.Fuyao.BaseURL = "https://fuyao.example" }},
		{"fuyao placeholder uppercase host", func(c *Config) { c.DataSources.Fuyao.BaseURL = "https://FUYAO.EXAMPLE/" }},
		{"fuyao bad scheme", func(c *Config) { c.DataSources.Fuyao.BaseURL = "ftp://fuyao.aicubes.cn" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load(writeConfig(t, minimalTOML()))
			if err != nil {
				t.Fatal(err)
			}
			tc.mutate(cfg)
			if err := cfg.Validate(); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestConfigSymlinkRejected(t *testing.T) {
	target := writeConfig(t, minimalTOML())
	link := filepath.Join(t.TempDir(), "link.toml")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(link); err == nil {
		t.Fatal("symlinked config must be rejected")
	}
}
