package transport

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestAccessKey(t *testing.T) {
	addr := startServer(t, &Server{Registry: newMemRegistry(), AccessKey: []byte("server-access-key-123")})

	// No key: registration, ID request and connection are refused.
	none := testCfg(addr, ModeRelay)
	none.DeviceKey = NewDeviceKey()
	if _, err := Listen(none, t.Logf); err == nil || !strings.Contains(err.Error(), "准入密钥") {
		t.Fatalf("listen without key: %v", err)
	}
	if _, err := RequestID(context.Background(), none, ""); err == nil || !strings.Contains(err.Error(), "准入密钥") {
		t.Fatalf("id without key: %v", err)
	}
	// Wrong key.
	wrong := none
	wrong.AccessKey = "something-else"
	if _, err := Listen(wrong, t.Logf); err == nil || !strings.Contains(err.Error(), "不正确") {
		t.Fatalf("listen with wrong key: %v", err)
	}

	// Right key on both ends: a relayed session works.
	host := testCfg(addr, ModeRelay)
	host.AccessKey = "server-access-key-123"
	host.DeviceKey = NewDeviceKey()
	view := testCfg(addr, ModeRelay)
	view.AccessKey = "server-access-key-123"
	vc, hc := connectPair(t, host, view)
	exercise(t, vc, hc)

	// A viewer without the key cannot reach that host.
	nokey := testCfg(addr, ModeRelay)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := Dial(ctx, nokey, t.Logf); err == nil || !strings.Contains(err.Error(), "准入密钥") {
		t.Fatalf("dial without key: %v", err)
	}
}

func TestAccessKeyAllowNone(t *testing.T) {
	addr := startServer(t, &Server{AccessKey: []byte("server-access-key-123"), AllowNoAccessKey: true})
	vc, hc := connectPair(t, testCfg(addr, ModeRelay), testCfg(addr, ModeRelay))
	exercise(t, vc, hc)
	// A wrong key is still refused.
	bad := testCfg(addr, ModeRelay)
	bad.Room = "other-pc"
	bad.AccessKey = "nope"
	if _, err := Listen(bad, t.Logf); err == nil {
		t.Fatal("wrong key accepted")
	}
}

func TestAccessProofBindsRequest(t *testing.T) {
	s := &Server{AccessKey: []byte("k-0123456789abcdef")}
	c := Config{AccessKey: "k-0123456789abcdef"}
	f := c.withAccess(frame{T: tConnect, Key: strings.Repeat("a", 64)})
	if err := s.checkAccess(f, time.Now()); err != nil {
		t.Fatal(err)
	}
	g := f
	g.Key = strings.Repeat("b", 64) // proof replayed for another room
	if err := s.checkAccess(g, time.Now()); err == nil {
		t.Fatal("proof accepted for another room")
	}
	if err := s.checkAccess(f, time.Now().Add(time.Hour)); err == nil {
		t.Fatal("stale proof accepted")
	}
}
