package config

import (
	"os"
	"testing"
)

func TestConfigPermissionsTrailingAndCalendarTime(t *testing.T) {
	p := writeConfig(t, minimalYAML())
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
	trailing := writeConfig(t, minimalYAML()+"---\nmode: dev\n")
	if _, err := Load(trailing); err == nil {
		t.Fatal("trailing YAML document must be rejected")
	}
	badCal := writeConfig(t, minimalYAML()+"engine:\n  calendar_refresh_at: \"25:99\"\n")
	if _, err := Load(badCal); err == nil {
		t.Fatal("invalid calendar_refresh_at must be rejected")
	}
}

func TestValidateMySQLDSNTLSModes(t *testing.T) {
	base := "u:p@tcp(127.0.0.1:3306)/d?parseTime=true&loc=UTC&clientFoundRows=true"
	if err := validateMySQLDSN(base); err != nil {
		t.Fatalf("base dsn should pass: %v", err)
	}
	if err := validateMySQLDSN(base + "&tls=true"); err != nil {
		t.Fatalf("tls=true should pass: %v", err)
	}
	for _, mode := range []string{"skip-verify", "false", "preferred"} {
		if err := validateMySQLDSN(base + "&tls=" + mode); err == nil {
			t.Fatalf("tls=%s must be rejected", mode)
		}
	}
}
