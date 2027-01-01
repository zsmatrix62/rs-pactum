package ocr

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker/emtl"
)

func TestSolverFixtures(t *testing.T) {
	s, err := NewSolver()
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"cap_a.jpg":    "0401",
		"c2.jpg":       "7025",
		"c3.jpg":       "3299",
		"c6.jpg":       "7177",
		"manual_1.jpg": "5127",
	}
	for name, want := range cases {
		raw, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		got, err := s.Solve(ctx, raw)
		cancel()
		if err != nil {
			t.Fatalf("%s: solve: %v", name, err)
		}
		if got != want {
			t.Fatalf("%s: got %q, want %q", name, got, want)
		}
	}
}

func TestSolverConcurrent(t *testing.T) {
	s, err := NewSolver()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join("testdata", "c3.jpg"))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			code, err := s.Solve(ctx, raw)
			if err != nil {
				errs <- err
				return
			}
			if code != "3299" {
				errs <- errors.New("unexpected code " + code)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestSolverRejectsBadInputAndCanceledContext(t *testing.T) {
	s, err := NewSolver()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Solve(context.Background(), []byte("not an image")); !errors.Is(err, emtl.ErrTransient) {
		t.Fatalf("bad input err = %v", err)
	}
	raw, err := os.ReadFile(filepath.Join("testdata", "cap_a.jpg"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Solve(ctx, raw); !errors.Is(err, emtl.ErrTransient) {
		t.Fatalf("canceled ctx err = %v", err)
	}
}

func TestParseModelRejectsCorruptData(t *testing.T) {
	if _, err := parseModel(nil); err == nil {
		t.Fatal("nil model should fail")
	}
	bad := append([]byte(nil), modelBytes...)
	bad[len(bad)-1] ^= 0xff
	if _, err := parseModel(bad); err == nil {
		t.Fatal("corrupt checksum should fail")
	}
	if _, err := parseModel(modelBytes[:len(modelBytes)/2]); err == nil {
		t.Fatal("truncated model should fail")
	}
}
