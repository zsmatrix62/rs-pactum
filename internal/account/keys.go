package account

import (
	"bufio"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"regexp"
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

func ReadKeyFile(path, envPrefix, mode, defaultKeyID string) (*Keyring, error) {
	kr := &Keyring{keys: make(map[string][32]byte), defaultID: defaultKeyID}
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
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("invalid key file line")
		}
		id := strings.TrimSpace(parts[0])
		if !keyIDPattern.MatchString(id) {
			return nil, fmt.Errorf("invalid key_id %q", id)
		}
		if _, dup := kr.keys[id]; dup {
			return nil, fmt.Errorf("duplicate key_id %q", id)
		}
		key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(parts[1]))
		if err != nil || len(key) != 32 {
			return nil, fmt.Errorf("key %q must be base64 of 32 bytes", id)
		}
		var k [32]byte
		copy(k[:], key)
		kr.keys[id] = k
		kr.order = append(kr.order, id)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if mode == "dev" && envPrefix != "" {
		for _, kv := range os.Environ() {
			parts := strings.SplitN(kv, "=", 2)
			if len(parts) != 2 || !strings.HasPrefix(parts[0], envPrefix) {
				continue
			}
			id := strings.TrimPrefix(parts[0], envPrefix)
			if !regexp.MustCompile(`^[a-z0-9_]+$`).MatchString(id) {
				return nil, fmt.Errorf("invalid dev env key_id %q", id)
			}
			key, err := base64.StdEncoding.DecodeString(parts[1])
			if err != nil || len(key) != 32 {
				return nil, fmt.Errorf("dev env key %q must be base64 of 32 bytes", id)
			}
			if _, dup := kr.keys[id]; dup {
				return nil, fmt.Errorf("duplicate key_id %q", id)
			}
			var k [32]byte
			copy(k[:], key)
			kr.keys[id] = k
			kr.order = append(kr.order, id)
		}
	}
	if len(kr.keys) == 0 {
		return nil, fmt.Errorf("keyring %s has no keys", path)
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

func GenerateKey() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b[:]), nil
}
