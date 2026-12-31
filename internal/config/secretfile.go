package config

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"time"
)

// ReadSecretFile reads a single secret from a regular 0600 file owned by the running user.
func ReadSecretFile(path string) (string, error) {
	if path == "" {
		return "", errors.New("secret file path is empty")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", fmt.Errorf("open secret file: %w", err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("secret file %s must be a regular file", path)
	}
	if st.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("secret file %s permissions must be <=0600", path)
	}
	if euid := os.Geteuid(); int(st.Sys().(*syscall.Stat_t).Uid) != euid {
		return "", fmt.Errorf("secret file %s must be owned by running user", path)
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024), 64*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		return line, nil
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("secret file %s is empty", path)
}

// ValidateTLSFiles verifies TLS certificate/key/CA files, permissions, and validity.
func ValidateTLSFiles(c TLSConfig) error {
	now := time.Now()
	certPEM, err := readRegularNoFollow(c.CertFile, 0o644, false)
	if err != nil {
		return fmt.Errorf("cert_file: %w", err)
	}
	keyPEM, err := readRegularNoFollow(c.KeyFile, 0o600, true)
	if err != nil {
		return fmt.Errorf("key_file: %w", err)
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return fmt.Errorf("tls key pair: %w", err)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return fmt.Errorf("parse certificate: %w", err)
	}
	if now.Before(leaf.NotBefore) || now.After(leaf.NotAfter) {
		return fmt.Errorf("certificate is not valid now (not_before=%s not_after=%s)", leaf.NotBefore.Format(time.RFC3339), leaf.NotAfter.Format(time.RFC3339))
	}
	if c.ClientCAFile != "" {
		caPEM, err := readRegularNoFollow(c.ClientCAFile, 0o644, false)
		if err != nil {
			return fmt.Errorf("client_ca_file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return errors.New("client_ca_file: no valid certificates")
		}
	}
	return nil
}

func readRegularNoFollow(path string, maxPerm os.FileMode, requireOwner bool) ([]byte, error) {
	if path == "" {
		return nil, errors.New("path is empty")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("must be a regular file")
	}
	if st.Mode().Perm()&^maxPerm != 0 {
		return nil, fmt.Errorf("permissions must be <=%04o", maxPerm)
	}
	if requireOwner {
		if euid := os.Geteuid(); int(st.Sys().(*syscall.Stat_t).Uid) != euid {
			return nil, errors.New("must be owned by running user")
		}
	}
	data, err := io.ReadAll(io.LimitReader(f, 4<<20))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, errors.New("file is empty")
	}
	return data, nil
}
