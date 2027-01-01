// Package ocr provides the in-process Go captcha solver used by the EMTL
// adapter. The model and inference run in this process behind the same
// CaptchaSolver interface; no sidecar or external runtime is required.
package ocr

import (
	"context"
	"fmt"
	"runtime"
	"sync"

	"github.com/zsmatrix62/rs-pactum/internal/broker/emtl"
)

// Solver is a concurrency-safe in-process EMTL captcha solver.
type Solver struct {
	model   *model
	workers int
}

var loaded struct {
	once sync.Once
	m    *model
	err  error
}

// NewSolver loads the embedded ddddocr model and returns a solver.
func NewSolver() (*Solver, error) {
	loaded.once.Do(func() {
		loaded.m, loaded.err = parseModel(modelBytes)
	})
	if loaded.err != nil {
		return nil, fmt.Errorf("%w: %v", emtl.ErrUnavailable, loaded.err)
	}
	workers := runtime.GOMAXPROCS(0)
	if workers > 8 {
		workers = 8
	}
	if workers < 1 {
		workers = 1
	}
	return &Solver{model: loaded.m, workers: workers}, nil
}

// Solve recognizes the numeric 4-character captcha image.
func (s *Solver) Solve(ctx context.Context, image []byte) (string, error) {
	if err := emtl.ValidateCaptchaImage(image); err != nil {
		return "", fmt.Errorf("%w: %v", emtl.ErrTransient, err)
	}
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("%w: %v", emtl.ErrTransient, err)
	}
	gray, w, h, err := preprocess(image)
	if err != nil {
		return "", fmt.Errorf("%w: %v", emtl.ErrTransient, err)
	}
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("%w: %v", emtl.ErrTransient, err)
	}
	code, err := s.model.recognize(ctx, gray, w, h, s.workers)
	if err != nil {
		return "", fmt.Errorf("%w: %v", emtl.ErrTransient, err)
	}
	if len(code) != 4 {
		// The live captcha is always 4 characters. Treat a short/long decode as
		// an invalid output so the login loop fetches a fresh image instead of
		// submitting a wrong code to the broker.
		return "", nil
	}
	return code, nil
}
