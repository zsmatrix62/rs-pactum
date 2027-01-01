package emtl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
)

// CaptchaSolver recognizes an EMTL captcha image.
type CaptchaSolver interface {
	Solve(ctx context.Context, image []byte) (string, error)
}

var (
	// ErrTransient marks a solver infrastructure failure (timeout, malformed
	// image, canceled context, model execution failure).
	ErrTransient = errors.New("emtl: captcha solver transient failure")
	// ErrUnavailable marks an unconfigured/unavailable solver.
	ErrUnavailable = errors.New("emtl: captcha solver unavailable")
)

// FixedCodeSolver always returns the configured code. It is for tests and
// fixed-fake sites only.
type FixedCodeSolver struct {
	Code string
}

func NewFixedCodeSolver(code string) *FixedCodeSolver {
	return &FixedCodeSolver{Code: code}
}

func (s FixedCodeSolver) Solve(_ context.Context, _ []byte) (string, error) {
	return s.Code, nil
}

// UnavailableSolver is the default solver when OCR is not configured.
type UnavailableSolver struct{}

func (UnavailableSolver) Solve(_ context.Context, _ []byte) (string, error) {
	return "", ErrUnavailable
}

const (
	maxCaptchaImageBytes = 1 << 20
	maxCaptchaDimension  = 2000
)

var pngMagic = []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}
var jpegMagic = []byte{0xff, 0xd8, 0xff}

// ValidateCaptchaImage validates size, PNG/JPEG magic and decoded dimensions.
func ValidateCaptchaImage(data []byte) error {
	if len(data) == 0 {
		return errors.New("empty captcha image")
	}
	if len(data) > maxCaptchaImageBytes {
		return errors.New("captcha image exceeds 1 MiB")
	}
	isPNG := bytes.HasPrefix(data, pngMagic)
	isJPEG := bytes.HasPrefix(data, jpegMagic)
	if !isPNG && !isJPEG {
		return errors.New("captcha image is not PNG or JPEG")
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("invalid captcha image: %v", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxCaptchaDimension || cfg.Height > maxCaptchaDimension {
		return errors.New("captcha image dimensions out of range")
	}
	return nil
}

func validCaptchaCode(code string) bool {
	if len(code) < 4 || len(code) > 6 {
		return false
	}
	for i := 0; i < len(code); i++ {
		c := code[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			return false
		}
	}
	return true
}
