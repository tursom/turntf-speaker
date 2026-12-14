package control

import (
	"context"
	"testing"
	"time"
)

func TestWatchNetworkCleanShutdownAndFingerprint(t *testing.T) {
	_ = networkFingerprint()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchNetwork(ctx, func() {})
	}()

	time.Sleep(30 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatalf("watchNetwork did not exit promptly on context cancel")
	}
}
