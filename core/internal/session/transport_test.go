package session

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mxpyrd/internal/transport"
)

// TestSessionOverPublicTransports runs a real host/viewer session through
// the coordination server, once over P2P and once through the relay.
func TestSessionOverPublicTransports(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	pc, err := net.ListenPacket("udp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	srv := &transport.Server{}
	go func() { _ = srv.Serve(ln) }()
	go func() { _ = transport.ServeSTUN(pc) }()

	base := transport.Config{
		Mode:            transport.ModeAuto,
		Server:          ln.Addr().String(),
		Room:            "session-test",
		Token:           "fedcba9876543210fedcba9876543210",
		IncludeLoopback: true,
	}

	var mu sync.Mutex
	var remotes []string
	src := &fakeSource{img: testImage(320, 240)}
	host := NewHost(src, &fakeSink{}, HostOptions{
		Password: "pw-123456",
		Logf:     t.Logf,
		OnClient: func(addr string, connected bool) {
			if connected {
				mu.Lock()
				remotes = append(remotes, addr)
				mu.Unlock()
			}
		},
	})
	tl, err := transport.Listen(base, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	if err := host.Serve(tl); err != nil {
		t.Fatal(err)
	}
	defer host.Stop()

	for _, mode := range []transport.Mode{transport.ModeP2P, transport.ModeRelay} {
		cfg := base
		cfg.Mode = mode
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		raw, err := transport.Dial(ctx, cfg, t.Logf)
		cancel()
		if err != nil {
			t.Fatalf("%s dial: %v", mode, err)
		}
		frames := make(chan struct{}, 4)
		client, err := DialConn(raw, "pw-123456", ClientOptions{
			OnFrame: func(b *Bitmap, dirty []DirtyRect) {
				if b.Width == 320 && b.Height == 240 {
					select {
					case frames <- struct{}{}:
					default:
					}
				}
			},
		})
		if err != nil {
			t.Fatalf("%s handshake: %v", mode, err)
		}
		client.Start()
		select {
		case <-frames:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: no frame received", mode)
		}
		client.Close()
		deadline := time.Now().Add(10 * time.Second)
		for host.hasSession() && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if host.hasSession() {
			t.Fatalf("%s: host session not released after viewer closed", mode)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(remotes) != 2 || !strings.HasPrefix(remotes[0], "p2p") || !strings.HasPrefix(remotes[1], "relay") {
		t.Fatalf("remote labels = %v", remotes)
	}

	// Wrong password still fails cleanly over the public path.
	raw, err := transport.Dial(context.Background(), base, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DialConn(raw, "wrong-password", ClientOptions{}); err == nil {
		t.Fatal("wrong password accepted")
	}
}

func TestFramePacingWindow(t *testing.T) {
	hs := &hostSession{stop: make(chan struct{}), ackCh: make(chan struct{}, 1)}
	// Without any ack the host is not paced (older viewers).
	hs.framesSent.Store(10)
	if !hs.waitForWindow() {
		t.Fatal("unpaced wait failed")
	}
	hs.onFrameAck(8)
	done := make(chan struct{})
	go func() { hs.waitForWindow(); close(done) }()
	select {
	case <-done:
		t.Fatal("did not wait with 2 frames in flight")
	case <-time.After(100 * time.Millisecond):
	}
	hs.onFrameAck(9)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("ack did not release the window")
	}
	// A stale (smaller) ack never moves the counter back.
	hs.onFrameAck(3)
	if hs.framesAcked.Load() != 9 {
		t.Fatalf("acked %d", hs.framesAcked.Load())
	}
}

func TestSASRequest(t *testing.T) {
	for _, withService := range []bool{true, false} {
		var calls atomic.Int32
		opts := HostOptions{Password: "pw-123456", AllowControl: true}
		if withService {
			opts.OnSAS = func() error { calls.Add(1); return nil }
		}
		host := NewHost(&fakeSource{img: testImage(64, 32)}, &fakeSink{}, opts)
		if err := host.Start("127.0.0.1:0"); err != nil {
			t.Fatalf("host start: %v", err)
		}
		notices := make(chan string, 4)
		client, err := Dial(host.Addr(), "pw-123456", ClientOptions{Logf: func(f string, a ...interface{}) {
			select {
			case notices <- fmt.Sprintf(f, a...):
			default:
			}
		}})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		client.Start()
		client.SendSAS()

		if withService {
			deadline := time.Now().Add(3 * time.Second)
			for calls.Load() == 0 && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
			}
			if calls.Load() != 1 {
				t.Fatalf("OnSAS called %d times", calls.Load())
			}
		} else {
			found := false
			deadline := time.After(3 * time.Second)
			for !found {
				select {
				case n := <-notices:
					found = strings.Contains(n, "Ctrl+Alt+Del")
				case <-deadline:
					t.Fatal("no notice for SAS without service")
				}
			}
		}
		client.Close()
		host.Stop()
	}
}
