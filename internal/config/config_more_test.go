package config

import (
	"os"
	"testing"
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
