package api

import (
	"context"
	"testing"
	"time"
)

func TestServerWaitTracksActiveHandlers(t *testing.T) {
	s := &Server{}
	s.beginRequest()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := s.Wait(ctx); err == nil {
		t.Fatal("expected wait timeout while handler is active")
	}
	done := make(chan error, 1)
	go func() { done <- s.Wait(context.Background()) }()
	s.endRequest()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("wait returned error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Wait did not return after handler finished")
	}
	if err := s.Wait(context.Background()); err != nil {
		t.Fatalf("idle wait returned error: %v", err)
	}
}
