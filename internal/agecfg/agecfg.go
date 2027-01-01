package agecfg

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"

	"filippo.io/age"
	"filippo.io/age/armor"
)

const binaryHeader = "age-encryption.org/v1"

// IsEncrypted reports whether raw looks like an age binary or armored file.
func IsEncrypted(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	return bytes.HasPrefix(trimmed, []byte(binaryHeader)) || bytes.HasPrefix(trimmed, []byte(armor.Header))
}

// GenerateKey creates a fresh X25519 age identity and recipient.
func GenerateKey() (identity, recipient string, err error) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		return "", "", err
	}
	return id.String(), id.Recipient().String(), nil
}

// Encrypt encrypts plain for one or more age X25519 recipients.
func Encrypt(plain []byte, recipients ...string) ([]byte, error) {
	if len(recipients) == 0 {
		return nil, errors.New("age: at least one recipient required")
	}
	parsed := make([]age.Recipient, 0, len(recipients))
	for _, raw := range recipients {
		r, err := age.ParseX25519Recipient(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("age: parse recipient: %w", err)
		}
		parsed = append(parsed, r)
	}
	var out bytes.Buffer
	w, err := age.Encrypt(&out, parsed...)
	if err != nil {
		return nil, fmt.Errorf("age: encrypt: %w", err)
	}
	if _, err := w.Write(plain); err != nil {
		_ = w.Close()
		return nil, fmt.Errorf("age: write plaintext: %w", err)
	}
	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("age: close ciphertext: %w", err)
	}
	return out.Bytes(), nil
}

// Decrypt decrypts an age binary or armored file with a single X25519 identity.
func Decrypt(ciphertext []byte, identity string) ([]byte, error) {
	id, err := age.ParseX25519Identity(strings.TrimSpace(identity))
	if err != nil {
		return nil, fmt.Errorf("age: parse identity: %w", err)
	}
	trimmed := bytes.TrimSpace(ciphertext)
	var src io.Reader = bytes.NewReader(ciphertext)
	if bytes.HasPrefix(trimmed, []byte(armor.Header)) {
		src = armor.NewReader(src)
	}
	plain, err := age.Decrypt(src, id)
	if err != nil {
		return nil, fmt.Errorf("age: decrypt: %w", err)
	}
	out, err := io.ReadAll(plain)
	if err != nil {
		return nil, fmt.Errorf("age: read plaintext: %w", err)
	}
	return out, nil
}

// ReadIdentityFile loads a single X25519 age identity from a regular file
// readable only by owner (0600/0400). Comment lines from age-keygen output are ignored.
func openNoFollow(path string) (*os.File, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("age: identity %s must not be a symlink: %w", path, err)
		}
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}

func ReadIdentityFile(path string) (string, error) {
	f, err := openNoFollow(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("age: identity %s must be a regular file", path)
	}
	if st.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("age: identity %s permissions must be 0600 or stricter", path)
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return "", err
	}
	var identity string
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if identity != "" {
			return "", errors.New("age: multiple identities in one file are not supported")
		}
		identity = line
	}
	if identity == "" {
		return "", errors.New("age: empty identity file")
	}
	if _, err := age.ParseX25519Identity(identity); err != nil {
		return "", fmt.Errorf("age: parse identity: %w", err)
	}
	return identity, nil
}

// Rewrap decrypts with oldIdentity and re-encrypts for newRecipients without
// writing the plaintext to disk.
func Rewrap(ciphertext []byte, oldIdentity string, newRecipients ...string) ([]byte, error) {
	plain, err := Decrypt(ciphertext, oldIdentity)
	if err != nil {
		return nil, err
	}
	defer clear(plain)
	return Encrypt(plain, newRecipients...)
}
