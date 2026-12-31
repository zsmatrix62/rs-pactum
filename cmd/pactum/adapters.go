package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/zsmatrix62/rs-pactum/internal/account"
	"github.com/zsmatrix62/rs-pactum/internal/broker"
	"github.com/zsmatrix62/rs-pactum/internal/broker/emtl"
	"github.com/zsmatrix62/rs-pactum/internal/broker/miaoxiang"
	"github.com/zsmatrix62/rs-pactum/internal/clock"
	"github.com/zsmatrix62/rs-pactum/internal/config"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
)

func buildBrokerFactory(cfg *config.Config, clk clock.Clock) (account.Factory, error) {
	var solver emtl.CaptchaSolver = emtl.UnavailableSolver{}
	if cfg.OCR.Mode == "unix" || cfg.OCR.Mode == "http" {
		token := ""
		if cfg.OCR.TokenFile != "" {
			v, err := config.ReadSecretFile(cfg.OCR.TokenFile)
			if err != nil {
				return nil, fmt.Errorf("read ocr token: %w", err)
			}
			token = v
		}
		solver = emtl.NewSidecarSolver(emtl.SidecarConfig{
			Socket: cfg.OCR.Socket, URL: cfg.OCR.URL, Token: token,
			Timeout: cfg.OCR.Timeout.D(), MaxInflight: cfg.OCR.MaxInflight,
			Now: clk.Now,
		})
	}
	emtlCfg := emtl.Config{
		BaseURL:        cfg.Brokers.EMTL.BaseURL,
		Timeout:        cfg.Brokers.EMTL.Timeout.D(),
		Captcha:        solver,
		CaptchaTimeout: cfg.OCR.Timeout.D(),
	}
	miaoCfg := miaoxiang.Config{
		BaseURL: cfg.Brokers.Miaoxiang.BaseURL,
		Timeout: cfg.Brokers.Miaoxiang.Timeout.D(),
		Clock:   clk,
	}
	return func(kind contract.BrokerType) (broker.Broker, error) {
		switch kind {
		case contract.BrokerEMTL:
			return emtl.NewAdapter(emtlCfg), nil
		case contract.BrokerMiaoxiang:
			return miaoxiang.NewAdapter(miaoCfg), nil
		default:
			return nil, fmt.Errorf("unsupported broker type %q", kind)
		}
	}, nil
}

func instanceLockName(prefix, serverUUID string, db ...string) string {
	joined := serverUUID
	if len(db) > 0 {
		joined += ":" + strings.Join(db, ":")
	}
	h := sha256.Sum256([]byte(joined))
	return prefix + hex.EncodeToString(h[:8])
}

type serveFileLock struct {
	file *os.File
}

func acquireServeFileLock() (*serveFileLock, error) {
	path := "/run/pactum/serve.lock"
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, errLockBusy
		}
		return nil, err
	}
	return &serveFileLock{file: f}, nil
}

func (l *serveFileLock) Release() {
	if l != nil && l.file != nil {
		_ = syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
		_ = l.file.Close()
	}
}

var errLockBusy = errors.New("serve lock is held by another process")
