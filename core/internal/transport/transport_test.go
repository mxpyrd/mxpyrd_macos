package transport

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func startServer(t *testing.T, srv *Server) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	pc, err := net.ListenPacket("udp", addr)
	if err != nil {
		t.Fatal(err)
	}
	if srv == nil {
		srv = &Server{}
	}
	go func() { _ = srv.Serve(ln) }()
	go func() { _ = ServeSTUN(pc) }()
	t.Cleanup(func() { _ = ln.Close(); _ = pc.Close() })
	return addr
}

func testCfg(server string, mode Mode) Config {
	return Config{
		Mode:            mode,
		Server:          server,
		Room:            "office-pc",
		Token:           "0123456789abcdef0123456789abcdef",
		P2PTimeout:      8 * time.Second,
		IncludeLoopback: true,
	}
}

// exercise checks a connection carries data both ways, including a payload
// big enough to need many KCP windows.
func exercise(t *testing.T, viewer, host net.Conn) {
	t.Helper()
	payload := make([]byte, 3<<20)
	_, _ = rand.Read(payload)
	errc := make(chan error, 2)
	go func() {
		_, err := viewer.Write(payload)
		errc <- err
	}()
	go func() {
		got := make([]byte, len(payload))
		_ = host.SetReadDeadline(time.Now().Add(20 * time.Second))
		if _, err := io.ReadFull(host, got); err != nil {
			errc <- err
			return
		}
		if !bytes.Equal(got, payload) {
			errc <- errors.New("payload corrupted viewer->host")
			return
		}
		_, err := host.Write([]byte("pong"))
		errc <- err
	}()
	for i := 0; i < 2; i++ {
		if err := <-errc; err != nil {
			t.Fatal(err)
		}
	}
	reply := make([]byte, 4)
	_ = viewer.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.ReadFull(viewer, reply); err != nil || string(reply) != "pong" {
		t.Fatalf("host->viewer: %q %v", reply, err)
	}
}

func connectPair(t *testing.T, hostCfg, viewCfg Config) (*Conn, net.Conn) {
	t.Helper()
	l, err := Listen(hostCfg, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := l.Accept()
		if err == nil {
			accepted <- c
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	vc, err := Dial(ctx, viewCfg, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = vc.Close() })
	select {
	case hc := <-accepted:
		t.Cleanup(func() { _ = hc.Close() })
		return vc, hc
	case <-time.After(15 * time.Second):
		t.Fatal("host never accepted")
	}
	return nil, nil
}

func TestP2P(t *testing.T) {
	addr := startServer(t, nil)
	vc, hc := connectPair(t, testCfg(addr, ModeAuto), testCfg(addr, ModeP2P))
	if vc.Path() != "p2p" || hc.(*Conn).Path() != "p2p" {
		t.Fatalf("paths %s/%s", vc.Path(), hc.(*Conn).Path())
	}
	exercise(t, vc, hc)
}

func TestForcedRelay(t *testing.T) {
	srv := &Server{}
	addr := startServer(t, srv)
	vc, hc := connectPair(t, testCfg(addr, ModeAuto), testCfg(addr, ModeRelay))
	if vc.Path() != "relay" || hc.(*Conn).Path() != "relay" {
		t.Fatalf("paths %s/%s", vc.Path(), hc.(*Conn).Path())
	}
	if srv.Relays() != 1 {
		t.Fatalf("relays = %d", srv.Relays())
	}
	exercise(t, vc, hc)
	_ = vc.Close()
	deadline := time.Now().Add(5 * time.Second)
	for srv.Relays() != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if srv.Relays() != 0 {
		t.Fatal("relay not released after close")
	}
}

func TestAutoFallsBackToRelay(t *testing.T) {
	addr := startServer(t, nil)
	view := testCfg(addr, ModeAuto)
	view.disableP2P = true // as if the NAT could not be punched
	vc, hc := connectPair(t, testCfg(addr, ModeAuto), view)
	if vc.Path() != "relay" {
		t.Fatalf("path %s", vc.Path())
	}
	exercise(t, vc, hc)
}

func TestRelayOnlyHostRefusesP2PQuickly(t *testing.T) {
	addr := startServer(t, nil)
	start := time.Now()
	vc, hc := connectPair(t, testCfg(addr, ModeRelay), testCfg(addr, ModeAuto))
	if vc.Path() != "relay" {
		t.Fatalf("path %s", vc.Path())
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("fallback took %v", time.Since(start))
	}
	exercise(t, vc, hc)

	l2cfg := testCfg(addr, ModeRelay)
	l2cfg.Room = "other"
	l2, err := Listen(l2cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Close()
	v2 := testCfg(addr, ModeP2P)
	v2.Room = "other"
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := Dial(ctx, v2, nil); err == nil || !strings.Contains(err.Error(), "仅服务器中转") {
		t.Fatalf("want refusal, got %v", err)
	}
}

func TestWrongTokenIsOffline(t *testing.T) {
	addr := startServer(t, nil)
	l, err := Listen(testCfg(addr, ModeAuto), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	v := testCfg(addr, ModeAuto)
	v.Token = strings.Repeat("x", 32)
	if _, err := Dial(context.Background(), v, nil); !errors.Is(err, ErrHostOffline) {
		t.Fatalf("want offline, got %v", err)
	}
}

func TestSequentialSessionsAndReregister(t *testing.T) {
	addr := startServer(t, nil)
	hostCfg := testCfg(addr, ModeAuto)
	l, err := Listen(hostCfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	for i, mode := range []Mode{ModeRelay, ModeP2P, ModeAuto} {
		go func() {
			if c, err := l.Accept(); err == nil {
				buf := make([]byte, 2)
				_, _ = io.ReadFull(c, buf)
				_, _ = c.Write(buf)
				time.AfterFunc(time.Second, func() { _ = c.Close() })
			}
		}()
		vc, err := Dial(context.Background(), testCfg(addr, mode), nil)
		if err != nil {
			t.Fatalf("session %d (%s): %v", i, mode, err)
		}
		_, _ = vc.Write([]byte("hi"))
		buf := make([]byte, 2)
		_ = vc.SetReadDeadline(time.Now().Add(10 * time.Second))
		if _, err := io.ReadFull(vc, buf); err != nil || string(buf) != "hi" {
			t.Fatalf("session %d echo: %q %v", i, buf, err)
		}
		_ = vc.Close()
	}

	// The same listener reconnecting (its control connection dropped) gets
	// its room back.
	l.mu.Lock()
	_ = l.ctrl.Close()
	l.mu.Unlock()
	waitOnline(t, l)
	if _, err := Dial(context.Background(), testCfg(addr, ModeRelay), nil); err != nil {
		t.Fatalf("after reconnect: %v", err)
	}

	// A different host for the same room is refused rather than kicking the
	// first one off (which made the two flap forever).
	if l2, err := Listen(hostCfg, nil); err == nil {
		l2.Close()
		t.Fatal("second host for a busy room was accepted")
	} else if !strings.Contains(err.Error(), msgRoomBusy) {
		t.Fatalf("want room busy, got %v", err)
	}
	if !l.Online() {
		t.Fatal("first host was knocked offline")
	}

	// Once the first host leaves, the room is free again.
	_ = l.Close()
	var l2 *Listener
	for i := 0; i < 50; i++ {
		if l2, err = Listen(hostCfg, nil); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("room not freed: %v", err)
	}
	defer l2.Close()
	if _, err := Dial(context.Background(), testCfg(addr, ModeRelay), nil); err != nil {
		t.Fatalf("after re-register: %v", err)
	}
}

func waitOnline(t *testing.T, l *Listener) {
	t.Helper()
	for i := 0; i < 40 && l.Online(); i++ {
		time.Sleep(50 * time.Millisecond)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		if l.Online() {
			return
		}
	}
	t.Fatal("listener did not come back online")
}

func TestCancelDial(t *testing.T) {
	addr := startServer(t, &Server{PairTimeout: time.Minute})
	// Host that registers but never answers incoming sessions.
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	cfg := testCfg(addr, ModeAuto)
	if err := writeFrame(c, frame{T: tRegister, Key: cfg.roomKey()}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := Dial(ctx, cfg, nil); err == nil {
		t.Fatal("expected error")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("cancel took %v", time.Since(start))
	}
}

func TestParseModeAndValidate(t *testing.T) {
	for in, want := range map[string]Mode{"": ModeLAN, "LAN": ModeLAN, "auto": ModeAuto, "p2p": ModeP2P, "relay": ModeRelay} {
		if got, err := ParseMode(in); err != nil || got != want {
			t.Fatalf("ParseMode(%q) = %v %v", in, got, err)
		}
	}
	if _, err := ParseMode("bogus"); err == nil {
		t.Fatal("bogus mode accepted")
	}
	c := testCfg("tls://relay.example.com:9528", ModeAuto)
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	c.Token = "short"
	if c.Validate() == nil {
		t.Fatal("short token accepted")
	}
	c = testCfg("relay.example.com", ModeAuto)
	if c.Validate() == nil {
		t.Fatal("missing port accepted")
	}
	if got := testCfg("tls://r.example.com:9528", ModeAuto).stunURLs()[0]; got != "stun:r.example.com:9528" {
		t.Fatal(got)
	}
}
