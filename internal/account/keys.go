package account

import (
	"bufio"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"syscall"
)

var keyIDPattern = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)

type Keyring struct {
	keys      map[string][32]byte
	order     []string
	defaultID string
}

func (k *Keyring) DefaultID() string              { return k.defaultID }
func (k *Keyring) Len() int                       { return len(k.keys) }
func (k *Keyring) Has(id string) bool             { _, ok := k.keys[id]; return ok }
func (k *Keyring) Key(id string) ([32]byte, bool) { v, ok := k.keys[id]; return v, ok }
func (k *Keyring) IDs() []string {
	out := make([]string, len(k.order))
	copy(out, k.order)
	return out
}

// NewKeyring builds a keyring from inline TOML config key entries.
func NewKeyring(entries map[string]string, defaultKeyID string) (*Keyring, error) {
	kr := &Keyring{keys: make(map[string][32]byte), defaultID: defaultKeyID}
	ids := make([]string, 0, len(entries))
	for id := range entries {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if !keyIDPattern.MatchString(id) {
			return nil, fmt.Errorf("invalid key_id %q", id)
		}
		key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(entries[id]))
		if err != nil || len(key) != 32 {
			return nil, fmt.Errorf("key %q must be base64 of 32 bytes", id)
		}
		var k [32]byte
		copy(k[:], key)
		kr.keys[id] = k
		kr.order = append(kr.order, id)
	}
	if len(kr.keys) == 0 {
		return nil, errors.New("keyring has no keys")
	}
	if defaultKeyID == "" {
		defaultKeyID = kr.order[len(kr.order)-1]
	}
	if _, ok := kr.keys[defaultKeyID]; !ok {
		return nil, fmt.Errorf("default key_id %q not in keyring", defaultKeyID)
	}
	kr.defaultID = defaultKeyID
	return kr, nil
}

// ReadKeyFile loads a keyring from a key=base64 file (used by tests and local tooling).
func ReadKeyFile(path, defaultKeyID string) (*Keyring, error) {
	if path == "" {
		return nil, errors.New("key file path is empty")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("open key file: %w", err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("key file %s must be a regular file", path)
	}
	if st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("key file %s permissions must be <=0600", path)
	}
	if euid := os.Geteuid(); int(st.Sys().(*syscall.Stat_t).Uid) != euid {
		return nil, fmt.Errorf("key file %s must be owned by running user", path)
	}
	entries := make(map[string]string)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			return nil, errors.New("invalid key file line")
		}
		id := strings.TrimSpace(parts[0])
		if _, dup := entries[id]; dup {
			return nil, fmt.Errorf("duplicate key_id %q", id)
		}
		entries[id] = strings.TrimSpace(parts[1])
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("keyring %s has no keys", path)
	}
	return NewKeyring(entries, defaultKeyID)
}

func GenerateKey() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b[:]), nil
}
