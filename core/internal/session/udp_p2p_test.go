package session

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"mxpyrd/internal/transport"
)

// TestVideoOverP2PDatagrams runs video through the real P2P transport: the
// datagrams share the ICE socket with KCP. Through the relay video stays on
// the stream.
func TestVideoOverP2PDatagrams(t *testing.T) {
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
		Room:            "udp-video-test",
		Token:           "0123456789abcdef0123456789abcdef",
		IncludeLoopback: true,
	}
	logs := make(chan string, 512)
	logf := func(format string, args ...interface{}) {
		t.Logf(format, args...)
		select {
		case logs <- format:
		default:
		}
	}
	src := &fakeSource{img: testImage(320, 240)}
	host := NewHost(src, &fakeSink{}, HostOptions{Password: "pw-123456", Logf: logf,
		Video: &fakeVideo{encCaps: CodecCapH264}})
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
		frames := make(chan frameSnap, 64)
		client, err := DialConn(raw, "pw-123456", ClientOptions{
			Logf:  logf,
			Video: &fakeVideo{decCaps: CodecCapH264},
			OnFrame: func(b *Bitmap, dirty []DirtyRect) {
				s := frameSnap{w: b.Width, h: b.Height, full: dirty == nil}
				i := (10*b.Width + 10) * 4
				copy(s.px[:], b.BGRA[i:i+4])
				select {
				case frames <- s:
				default:
				}
			},
		})
		if err != nil {
			t.Fatalf("%s handshake: %v", mode, err)
		}
		client.Start()
		r := &videoRun{host: host, client: client, frames: frames, logs: logs}
		if mode == transport.ModeP2P {
			waitLog(t, logs, "画面改走 UDP", 10*time.Second)
		}
		for v := byte(60); v < 66; v++ {
			paintCorner(src, v)
			waitPixel(t, r, v)
		}
		host.mu.Lock()
		hs := host.sess
		host.mu.Unlock()
		u := hs.udpState()
		switch mode {
		case transport.ModeP2P:
			if u == nil || u.kind != udpKindP2P || u.shardsSent.Load() == 0 {
				t.Fatal("P2P video did not use datagrams")
			}
		case transport.ModeRelay:
			if u != nil {
				t.Fatal("relay session got a datagram path")
			}
		}
		client.Close()
		deadline := time.Now().Add(10 * time.Second)
		for host.hasSession() && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		// Drain logs of this round.
		for len(logs) > 0 {
			l := <-logs
			_ = strings.TrimSpace(l)
		}
	}
}
