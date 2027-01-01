package account

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestLockForContextCancelAndCleanup(t *testing.T) {
	s := &Service{locks: map[string]*lockEntry{}}
	unlock, err := s.lockFor(context.Background(), "acct:k")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := s.lockFor(ctx, "acct:k"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context deadline exceeded, got %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("lockFor waited past context deadline")
	}
	s.mu.Lock()
	n := len(s.locks)
	s.mu.Unlock()
	if n != 1 {
		t.Fatalf("canceled wait leaked lock entry: %d", n)
	}
	unlock()
	s.mu.Lock()
	n = len(s.locks)
	s.mu.Unlock()
	if n != 0 {
		t.Fatalf("lock entry not cleaned up: %d", n)
	}
	unlock2, err := s.lockFor(context.Background(), "acct:k")
	if err != nil {
		t.Fatal(err)
	}
	unlock2()
}
