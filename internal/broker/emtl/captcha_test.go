package emtl

import (
	"context"
	"errors"
	"testing"
)

func TestValidateCaptchaImage(t *testing.T) {
	valid := tinyPNG(t)
	if err := ValidateCaptchaImage(valid); err != nil {
		t.Fatalf("valid png rejected: %v", err)
	}
	cases := map[string][]byte{
		"empty":     nil,
		"non-image": []byte("not an image"),
		"too-large": append([]byte{0xff, 0xd8, 0xff}, make([]byte, maxCaptchaImageBytes)...),
	}
	for name, data := range cases {
		if err := ValidateCaptchaImage(data); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestValidCaptchaCode(t *testing.T) {
	for _, ok := range []string{"1234", "AB12", "aBcDe6"} {
		if !validCaptchaCode(ok) {
			t.Errorf("%q should be valid", ok)
		}
	}
	for _, bad := range []string{"", "123", "1234567", "12-4", "验证码"} {
		if validCaptchaCode(bad) {
			t.Errorf("%q should be invalid", bad)
		}
	}
}

func TestFixedAndUnavailableSolvers(t *testing.T) {
	code, err := FixedCodeSolver{Code: "AB12"}.Solve(context.Background(), nil)
	if err != nil || code != "AB12" {
		t.Fatalf("fixed solver = %q, %v", code, err)
	}
	if _, err := (UnavailableSolver{}).Solve(context.Background(), nil); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("unavailable solver err = %v", err)
	}
}
