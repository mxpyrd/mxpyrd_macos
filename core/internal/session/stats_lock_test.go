package session

import (
	"testing"
	"time"
)

// TestStatsLockOrder guards against the v1.14.0 deadlock: the decoder holds
// videoMu and then takes statsMu, so Stats must never hold statsMu while it
// waits for videoMu.
func TestStatsLockOrder(t *testing.T) {
	c := &Client{}
	c.videoMu.Lock()
	go func() { _ = c.Stats() }()
	time.Sleep(50 * time.Millisecond)
	got := make(chan struct{})
	go func() {
		c.statsMu.Lock()
		c.statsMu.Unlock()
		close(got)
	}()
	select {
	case <-got:
	case <-time.After(time.Second):
		t.Fatal("Stats holds statsMu while waiting for videoMu")
	}
	c.videoMu.Unlock()
}
