package transport

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// memRegistry is a minimal Registry for tests.
type memRegistry struct {
	mu     sync.Mutex
	ids    map[string]string // id -> pub
	keys   map[string]string // room key -> pub
	next   int
	legacy bool
}

func newMemRegistry() *memRegistry {
	return &memRegistry{ids: map[string]string{}, keys: map[string]string{}, next: 100000001, legacy: true}
}

func (r *memRegistry) RequestID(pub, want string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, p := range r.ids {
		if p == pub {
			return id, nil
		}
	}
	if want != "" {
		if p, ok := r.ids[want]; !ok || p == pub {
			r.ids[want] = pub
			return want, nil
		}
	}
	id := fmt.Sprint(r.next)
	r.next++
	r.ids[id] = pub
	return id, nil
}

func (r *memRegistry) ClaimKey(key, room, pub string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if owner, ok := r.keys[key]; ok && owner != pub {
		return errors.New("该 ID 属于另一台设备")
	}
	if pub == "" {
		if !r.legacy {
			return errors.New("请升级客户端")
		}
		return nil
	}
	if p, ok := r.ids[room]; ok && p != pub {
		return errors.New("该 ID 属于另一台设备")
	}
	r.keys[key] = pub
	return nil
}

type fixedBalancer struct {
	addr  string
	self  bool
	mu    sync.Mutex
	picks int
}

func (b *fixedBalancer) Pick(string) (string, bool, bool) {
	b.mu.Lock()
	b.picks++
	b.mu.Unlock()
	return b.addr, b.self, true
}
func (b *fixedBalancer) Done(string) {}

func TestRequestIDOldServer(t *testing.T) {
	addr := startServer(t, nil)
	cfg := testCfg(addr, ModeRelay)
	cfg.DeviceKey = NewDeviceKey()
	if _, err := RequestID(context.Background(), cfg, "123456789"); !errors.Is(err, ErrIDUnsupported) {
		t.Fatalf("want ErrIDUnsupported, got %v", err)
	}
	// Listen still works with the local ID.
	ln, err := Listen(cfg, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if !ln.Online() {
		t.Fatal("not online")
	}
}

func TestIDAssignedAndProtected(t *testing.T) {
	reg := newMemRegistry()
	addr := startServer(t, &Server{Registry: reg})

	// Device A keeps its own free ID.
	a := testCfg(addr, ModeRelay)
	a.Room = "123456789"
	a.DeviceKey = NewDeviceKey()
	var gotID string
	a.OnID = func(id string) { gotID = id }
	lnA, err := Listen(a, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer lnA.Close()
	if gotID != "" {
		t.Fatalf("free ID should be kept, got new %q", gotID)
	}
	// Asking again returns the same ID.
	if id, err := RequestID(context.Background(), a, ""); err != nil || id != "123456789" {
		t.Fatalf("same device: %q %v", id, err)
	}

	// Device B wanting the same ID gets a new one.
	b := a
	b.DeviceKey = NewDeviceKey()
	b.OnID = func(id string) { gotID = id }
	lnB, err := Listen(b, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer lnB.Close()
	if gotID == "" || gotID == "123456789" {
		t.Fatalf("second device should get a new ID, got %q", gotID)
	}

	// An old client (no device key) cannot take A's room key.
	old := testCfg(addr, ModeRelay)
	old.Room = "123456789"
	if _, err := Listen(old, t.Logf); err == nil || !strings.Contains(err.Error(), "另一台设备") {
		t.Fatalf("old client should be refused, got %v", err)
	}

	// A viewer reaches A by its ID.
	v := testCfg(addr, ModeRelay)
	v.Room = "123456789"
	accepted := make(chan error, 1)
	go func() {
		c, err := lnA.Accept()
		if err == nil {
			defer c.Close()
			buf := make([]byte, 2)
			_, err = c.Read(buf)
			if err == nil && string(buf) != "hi" {
				err = errors.New("bad data")
			}
		}
		accepted <- err
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	vc, err := Dial(ctx, v, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer vc.Close()
	_, _ = vc.Write([]byte("hi"))
	if err := <-accepted; err != nil {
		t.Fatal(err)
	}
}

func TestBadSignatureRefused(t *testing.T) {
	addr := startServer(t, &Server{Registry: newMemRegistry()})
	cfg := testCfg(addr, ModeRelay)
	cfg.DeviceKey = NewDeviceKey()
	c, err := cfg.dialServer(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	pub := DevicePub(cfg.DeviceKey)
	other := NewDeviceKey()
	ts := time.Now().Unix()
	_ = writeFrame(c, frame{T: tRequestID, Pub: pub, TS: ts, Sig: sign(other, idMessage(pub, "", ts))})
	f, err := readFrame(bufioReader(c))
	if err != nil || f.T != tError || !strings.Contains(f.Msg, "签名") {
		t.Fatalf("want signature error, got %+v %v", f, err)
	}
}

func TestRelayRedirect(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	relay := &Server{RelaySecret: secret, RelayOnly: true}
	relayAddr := startServer(t, relay)
	bal := &fixedBalancer{addr: relayAddr}
	idAddr := startServer(t, &Server{Registry: newMemRegistry(), Balancer: bal, RelaySecret: secret})

	host := testCfg(idAddr, ModeRelay)
	host.DeviceKey = NewDeviceKey()
	host.Room = "222333444"
	ln, err := Listen(host, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan *Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			got <- c.(*Conn)
		}
	}()
	v := testCfg(idAddr, ModeRelay)
	v.Room = "222333444"
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	vc, err := Dial(ctx, v, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer vc.Close()
	var hc *Conn
	select {
	case hc = <-got:
	case <-time.After(10 * time.Second):
		t.Fatal("host got no session")
	}
	defer hc.Close()
	if !strings.Contains(vc.RemoteAddr().String(), relayAddr) || !strings.Contains(hc.RemoteAddr().String(), relayAddr) {
		t.Fatalf("not via relay %s: viewer %s host %s", relayAddr, vc.RemoteAddr(), hc.RemoteAddr())
	}
	if relay.Relays() != 1 {
		t.Fatalf("relay sessions = %d", relay.Relays())
	}
	exercise(t, vc, hc)

	// Status answers the load.
	st, err := v.statusOf(relayAddr)
	if err != nil || st.N != 1 {
		t.Fatalf("status: %+v %v", st, err)
	}
	// The relay node refuses registrations.
	bad := testCfg(relayAddr, ModeRelay)
	if _, err := Listen(bad, t.Logf); err == nil || !strings.Contains(err.Error(), "只做中继") {
		t.Fatalf("relay node should refuse register: %v", err)
	}
}

func TestRelayTicketChecks(t *testing.T) {
	sec := []byte("s3cret-s3cret-s3cret")
	now := time.Now()
	tok := MakeRelayTicket(sec, "abc", now.Add(time.Minute))
	if sid, err := checkRelayTicket(sec, tok, now); err != nil || sid != "abc" {
		t.Fatalf("valid ticket: %q %v", sid, err)
	}
	if _, err := checkRelayTicket([]byte("other"), tok, now); err == nil {
		t.Fatal("wrong secret accepted")
	}
	if _, err := checkRelayTicket(sec, tok, now.Add(2*time.Minute)); err == nil {
		t.Fatal("expired ticket accepted")
	}
}

func TestBalancerSelfKeepsClassicRelay(t *testing.T) {
	bal := &fixedBalancer{self: true}
	addr := startServer(t, &Server{Balancer: bal})
	h := testCfg(addr, ModeRelay)
	ln, err := Listen(h, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		if c, err := ln.Accept(); err == nil {
			buf := make([]byte, 1)
			_, _ = c.Read(buf)
			_, _ = c.Write(buf)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	vc, err := Dial(ctx, h, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer vc.Close()
	_, _ = vc.Write([]byte("x"))
	buf := make([]byte, 1)
	_ = vc.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := vc.Read(buf); err != nil {
		t.Fatal(err)
	}
	if bal.picks != 1 {
		t.Fatalf("picks=%d", bal.picks)
	}
}

func bufioReader(c interface{ Read([]byte) (int, error) }) *bufio.Reader { return bufio.NewReader(c) }
