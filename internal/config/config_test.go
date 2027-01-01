package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zsmatrix62/rs-pactum/internal/agecfg"
)

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const validKey = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="

func minimalTOML() string {
	return `mode = "dev"

[db]
dsn = "u:p@tcp(127.0.0.1:3306)/d?parseTime=true&loc=UTC&clientFoundRows=true"
migrate_dsn = "u:p@tcp(127.0.0.1:3306)/d?parseTime=true&loc=UTC&clientFoundRows=true"

[keys]
encryption_default_key_id = "enc_v1"
fingerprint_default_key_id = "fp_v1"
fuyao_api_key = "fuyao-test-key"

[keys.encryption]
enc_v1 = "` + validKey + `"

[keys.fingerprint]
fp_v1 = "` + validKey + `"

[data_sources.tdx]
base_url = "tcp://127.0.0.1:7709"

[data_sources.fuyao]
base_url = "https://fuyao.aicubes.cn"
`
}

func TestLoadStrict(t *testing.T) {
	p := writeConfig(t, minimalTOML())
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != "dev" || cfg.Engine.SubmitTimeout.D().Seconds() != 20 {
		t.Fatalf("defaults not applied: %+v", cfg)
	}
	// Unknown field rejected.
	p2 := writeConfig(t, minimalTOML()+"\n[unknown_section]\nfoo = 1\n")
	if _, err := Load(p2); err == nil {
		t.Fatal("expected unknown field error")
	}
	// Duplicate key rejected.
	pDup := writeConfig(t, "mode = \"dev\"\nmode = \"prod\"\n"+minimalTOML()[len("mode = \"dev\"\n"):])
	if _, err := Load(pDup); err == nil {
		t.Fatal("expected duplicate key error")
	}
	// World-readable config rejected.
	p3 := writeConfig(t, minimalTOML())
	_ = os.Chmod(p3, 0o644)
	if _, err := Load(p3); err == nil {
		t.Fatal("expected permission error")
	}
	// Non-loopback plaintext rejected.
	bad := minimalTOML() + "\n[http]\nlisten = \"0.0.0.0:8080\"\n"
	p4 := writeConfig(t, bad)
	if _, err := Load(p4); err == nil {
		t.Fatal("expected non-loopback TLS requirement")
	}
}

func TestConfigIgnoresEnvOverrides(t *testing.T) {
	t.Setenv("PACTUM_LOG_LEVEL", "debug")
	t.Setenv("PACTUM_CONFIG", "/nonexistent/config.toml")
	t.Setenv("PACTUM_MASTER_KEYS_FILE", "/nonexistent/master.keys")
	t.Setenv("PACTUM_MASTER_KEY_enc_v1", "AAAA")
	p := writeConfig(t, minimalTOML())
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("env must not affect explicit config: %v", err)
	}
	if cfg.Log.Level != "info" || len(cfg.Keys.Encryption) != 1 {
		t.Fatalf("unexpected env override: %+v", cfg)
	}
}

func TestAgeEncryptedConfig(t *testing.T) {
	identity, recipient, err := agecfg.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(t.TempDir(), "active.key")
	if err := os.WriteFile(keyPath, []byte("# created: 2027-01-01T00:00:00Z\n# public key: age1example\n"+identity+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	plainPath := writeConfig(t, minimalTOML()+"\n[log]\nlevel = \"debug\"\n")
	plain, err := os.ReadFile(plainPath)
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := agecfg.Encrypt(plain, recipient)
	if err != nil {
		t.Fatal(err)
	}
	encPath := filepath.Join(t.TempDir(), "pactum.toml.age")
	if err := os.WriteFile(encPath, cipher, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadWithAgeIdentity(encPath, keyPath)
	if err != nil {
		t.Fatalf("load encrypted config: %v", err)
	}
	if cfg.Log.Level != "debug" {
		t.Fatalf("decrypted config not used: %+v", cfg.Log)
	}
	// Default identity lookup via $HOME/.config/pactum/age/active.key.
	home := t.TempDir()
	keyDir := filepath.Join(home, ".config", "pactum", "age")
	if err := os.MkdirAll(keyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keyDir, "active.key"), []byte(identity+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	if _, err := Load(encPath); err != nil {
		t.Fatalf("load with default identity: %v", err)
	}
	// Wrong/missing identity and tampered ciphertext fail closed.
	otherID, _, err := agecfg.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	otherKey := filepath.Join(t.TempDir(), "other.key")
	if err := os.WriteFile(otherKey, []byte(otherID+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadWithAgeIdentity(encPath, otherKey); err == nil {
		t.Fatal("wrong identity must fail")
	}
	if _, err := LoadWithAgeIdentity(encPath, filepath.Join(t.TempDir(), "missing.key")); err == nil {
		t.Fatal("missing identity must fail")
	}
	tampered := append([]byte(nil), cipher...)
	tampered[len(tampered)-1] ^= 0xff
	tamperPath := filepath.Join(t.TempDir(), "tampered.age")
	if err := os.WriteFile(tamperPath, tampered, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadWithAgeIdentity(tamperPath, keyPath); err == nil {
		t.Fatal("tampered ciphertext must fail")
	}
	if err := os.Chmod(encPath, 0o666); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadWithAgeIdentity(encPath, keyPath); err == nil {
		t.Fatal("world-writable encrypted config must fail")
	}
}

func TestContainerPlaintextHTTPValidation(t *testing.T) {
	base := minimalTOML() + "\n[http]\nlisten = \"0.0.0.0:18080\"\n"
	if _, err := Load(writeConfig(t, base)); err == nil {
		t.Fatal("non-loopback plaintext without explicit container flag must fail")
	}
	if _, err := Load(writeConfig(t, base+"allow_plaintext_container = true\n")); err != nil {
		t.Fatalf("container plaintext flag should allow non-loopback HTTP: %v", err)
	}
}

func TestTDXAddressesConfig(t *testing.T) {
	content := strings.Replace(minimalTOML(), "[data_sources.tdx]\nbase_url = \"tcp://127.0.0.1:7709\"", "[data_sources.tdx]\naddresses = [\"tcp://127.0.0.1:7709\", \"tcp://127.0.0.2:7709\"]", 1)
	p := writeConfig(t, content)
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("load addresses: %v", err)
	}
	if len(cfg.DataSources.TDX.Addresses) != 2 || cfg.DataSources.TDX.Addresses[0] != "tcp://127.0.0.1:7709" || cfg.DataSources.TDX.Addresses[1] != "tcp://127.0.0.2:7709" {
		t.Fatalf("tdx addresses = %+v", cfg.DataSources.TDX.Addresses)
	}
	if cfg.DataSources.TDX.Timeout.D().Seconds() != 5 {
		t.Fatalf("tdx timeout = %v", cfg.DataSources.TDX.Timeout.D())
	}
}

func TestOCRConfig(t *testing.T) {
	p := writeConfig(t, minimalTOML()+"\n[ocr]\nmode = \"internal\"\ntimeout = \"5s\"\n")
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("internal ocr should load: %v", err)
	}
	if cfg.OCR.Mode != "internal" || cfg.OCR.Timeout.D().Seconds() != 5 {
		t.Fatalf("unexpected ocr config: %+v", cfg.OCR)
	}
	p2 := writeConfig(t, minimalTOML()+"\n[ocr]\nmode = \"unix\"\n")
	if _, err := Load(p2); err == nil {
		t.Fatal("sidecar mode must be rejected")
	}
	p3 := writeConfig(t, minimalTOML()+"\n[ocr]\nmode = \"internal\"\n  socket = \"/tmp/x.sock\"\n")
	if _, err := Load(p3); err == nil {
		t.Fatal("removed sidecar field must be rejected")
	}
	p4 := writeConfig(t, minimalTOML()+"\n[ocr]\nmode = \"internal\"\ntimeout = \"6s\"\n")
	if _, err := Load(p4); err == nil {
		t.Fatal("ocr timeout out of range must be rejected")
	}
}
