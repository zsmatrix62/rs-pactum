package config

import (
	"os"
	"path/filepath"
	"testing"
)

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func minimalYAML() string {
	return `mode: dev
db:
  dsn: "u:p@tcp(127.0.0.1:3306)/d?parseTime=true&loc=UTC&clientFoundRows=true"
  migrate_dsn: "u:p@tcp(127.0.0.1:3306)/d?parseTime=true&loc=UTC&clientFoundRows=true"
keys:
  encryption_file: /tmp/m.keys
  fingerprint_file: /tmp/f.keys
  encryption_default_key_id: enc_v1
  fingerprint_default_key_id: fp_v1
  fuyao_api_key_file: /tmp/fuyao.key
data_sources:
  tdx:
    base_url: "tcp://127.0.0.1:7709"
  fuyao:
    base_url: "https://fuyao.example"
`
}

func TestLoadStrict(t *testing.T) {
	p := writeConfig(t, minimalYAML())
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != "dev" || cfg.Engine.SubmitTimeout.D().Seconds() != 20 {
		t.Fatalf("defaults not applied: %+v", cfg)
	}
	// Unknown field rejected.
	p2 := writeConfig(t, minimalYAML()+"unknown_field: true\n")
	if _, err := Load(p2); err == nil {
		t.Fatal("expected unknown field error")
	}
	// World-readable config rejected.
	p3 := writeConfig(t, minimalYAML())
	_ = os.Chmod(p3, 0o644)
	if _, err := Load(p3); err == nil {
		t.Fatal("expected permission error")
	}
	// Non-loopback plaintext rejected.
	bad := minimalYAML() + "http:\n  listen: 0.0.0.0:8080\n"
	p4 := writeConfig(t, bad)
	if _, err := Load(p4); err == nil {
		t.Fatal("expected non-loopback TLS requirement")
	}
}

func TestProdRejectsDevEnvKey(t *testing.T) {
	p := writeConfig(t, minimalYAML())
	t.Setenv("PACTUM_MASTER_KEY_enc_v1", "AAAA")
	// mode dev allows it; prod rejects it.
	if _, err := Load(p); err != nil {
		t.Fatalf("dev mode should allow env key: %v", err)
	}
	prod := minimalYAML()
	prod = "mode: prod\n" + prod[len("mode: dev\n"):]
	p2 := writeConfig(t, prod)
	if _, err := Load(p2); err == nil {
		t.Fatal("prod mode must reject env key")
	}
}

func TestOCRConfig(t *testing.T) {
	p := writeConfig(t, minimalYAML()+"ocr:\n  mode: internal\n  timeout: 5s\n")
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("internal ocr should load: %v", err)
	}
	if cfg.OCR.Mode != "internal" || cfg.OCR.Timeout.D().Seconds() != 5 {
		t.Fatalf("unexpected ocr config: %+v", cfg.OCR)
	}
	p2 := writeConfig(t, minimalYAML()+"ocr:\n  mode: unix\n")
	if _, err := Load(p2); err == nil {
		t.Fatal("sidecar mode must be rejected")
	}
	p3 := writeConfig(t, minimalYAML()+"ocr:\n  mode: internal\n  socket: /tmp/x.sock\n")
	if _, err := Load(p3); err == nil {
		t.Fatal("removed sidecar field must be rejected")
	}
	p4 := writeConfig(t, minimalYAML()+"ocr:\n  mode: internal\n  timeout: 6s\n")
	if _, err := Load(p4); err == nil {
		t.Fatal("ocr timeout out of range must be rejected")
	}
}
