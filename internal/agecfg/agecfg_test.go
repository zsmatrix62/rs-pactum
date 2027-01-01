package agecfg

import (
	"bytes"
	"os"
	"testing"

	"filippo.io/age/armor"
)

func TestReadIdentityFile(t *testing.T) {
	identity, _, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	good := dir + "/active.key"
	content := "# created: 2027-01-01T00:00:00Z\n# public key: age1example\n\n" + identity + "\n"
	if err := os.WriteFile(good, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadIdentityFile(good)
	if err != nil || got != identity {
		t.Fatalf("got=%q err=%v", got, err)
	}
	if err := os.Chmod(good, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadIdentityFile(good); err == nil {
		t.Fatal("world-readable identity must fail")
	}
	if _, err := ReadIdentityFile(dir); err == nil {
		t.Fatal("directory identity must fail")
	}
}

func TestReadIdentityFileRejectsSymlink(t *testing.T) {
	identity, _, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	target := dir + "/target.key"
	if err := os.WriteFile(target, []byte(identity+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := dir + "/active.key"
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadIdentityFile(link); err == nil {
		t.Fatal("symlinked identity must be rejected")
	}
}

func TestRoundTripAndRewrap(t *testing.T) {
	identity, recipient, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	plain := []byte("mode = \"prod\"\nsecret = \"value\"\n")
	cipher, err := Encrypt(plain, recipient)
	if err != nil {
		t.Fatal(err)
	}
	if !IsEncrypted(cipher) {
		t.Fatal("ciphertext not recognized as age")
	}
	if bytes.Contains(cipher, []byte("secret")) {
		t.Fatal("plaintext leaked in ciphertext")
	}
	got, err := Decrypt(cipher, identity)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("decrypt=%q err=%v", got, err)
	}
	otherIdentity, _, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Decrypt(cipher, otherIdentity); err == nil {
		t.Fatal("wrong identity must fail")
	}
	tampered := append([]byte(nil), cipher...)
	tampered[len(tampered)-1] ^= 0xff
	if _, err := Decrypt(tampered, identity); err == nil {
		t.Fatal("tampered ciphertext must fail")
	}
	newIdentity, newRecipient, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	rewrapped, err := Rewrap(cipher, identity, newRecipient)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Decrypt(rewrapped, identity); err == nil {
		t.Fatal("old identity must not decrypt rewrapped ciphertext")
	}
	got, err = Decrypt(rewrapped, newIdentity)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("rewrap decrypt=%q err=%v", got, err)
	}
}

func TestArmoredCiphertext(t *testing.T) {
	identity, recipient, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	aw := armor.NewWriter(&buf)
	enc, err := Encrypt([]byte("hello"), recipient)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := aw.Write(enc); err != nil {
		t.Fatal(err)
	}
	if err := aw.Close(); err != nil {
		t.Fatal(err)
	}
	if !IsEncrypted(buf.Bytes()) {
		t.Fatal("armored ciphertext not recognized")
	}
	plain, err := Decrypt(buf.Bytes(), identity)
	if err != nil || string(plain) != "hello" {
		t.Fatalf("plain=%q err=%v", plain, err)
	}
}
