package transport

import (
	"testing"
	"time"
)

func TestP2PTimeoutClamp(t *testing.T) {
	for _, c := range []struct{ in, want time.Duration }{
		{0, 12 * time.Second},
		{time.Second, MinP2PTimeout},
		{30 * time.Second, 30 * time.Second},
		{5 * time.Minute, MaxP2PTimeout},
	} {
		if got := (Config{P2PTimeout: c.in}).p2pTimeout(); got != c.want {
			t.Errorf("%v: got %v want %v", c.in, got, c.want)
		}
	}
}
