package mxpyrdcore

import (
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"mxpyrd/internal/session"
	"mxpyrd/internal/transport"
)

// --- fake Windows host ------------------------------------------------------

type src struct{ img *session.Image }

func (s *src) Capture(int, int) (*session.Image, error) { return s.img, nil }
func (s *src) Cursor() session.Cursor                   { return session.Cursor{Visible: true, NX: 100, NY: 200} }
func (s *src) Size() (int, int)                         { return s.img.Width, s.img.Height }
func (s *src) Monitors() []session.Monitor {
	return []session.Monitor{{Width: s.img.Width, Height: s.img.Height, Primary: true}}
}

type sink struct {
	mu   sync.Mutex
	keys []string
	btn  []string
}

func (k *sink) MouseMove(nx, ny int) {}
func (k *sink) MouseButton(b int, down bool) {
	k.mu.Lock()
	k.btn = append(k.btn, map[bool]string{true: "d", false: "u"}[down])
	k.mu.Unlock()
}
func (k *sink) MouseWheel(int) {}
func (k *sink) Key(vk, scan uint16, ext, down bool) {
	if down {
		k.mu.Lock()
		k.keys = append(k.keys, string(rune(vk)))
		k.mu.Unlock()
	}
}
func (k *sink) ReleaseAll() {}
func (k *sink) snapshot() (string, int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return strings.Join(k.keys, ""), len(k.btn)
}

type clip struct {
	mu sync.Mutex
	t  string
}

func (c *clip) Text() (string, error) { c.mu.Lock(); defer c.mu.Unlock(); return c.t, nil }
func (c *clip) SetText(t string) error {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
	return nil
}

// enc is a pretend H.264 encoder producing Annex-B units.
type enc struct{ n int }

func (e *enc) Encode(img *session.Image, forceKey bool) ([]byte, bool, error) {
	key := forceKey || e.n == 0
	e.n++
	if key {
		return []byte{0, 0, 0, 1, 0x67, 1, 2, 0, 0, 0, 1, 0x68, 3, 0, 0, 0, 1, 0x65, 9, 9}, true, nil
	}
	return []byte{0, 0, 0, 1, 0x41, byte(e.n)}, false, nil
}
func (e *enc) SetBitrate(int) error { return nil }
func (e *enc) Name() string         { return "fake264" }
func (e *enc) Hardware() bool       { return false }
func (e *enc) Close()               {}

type encF struct{}

func (encF) EncoderCaps() uint8 { return session.CodecCapH264 | session.CodecCapH265 }
func (encF) NewEncoder(codec byte, w, h, fps, kbps int, hw bool) (session.VideoEncoder, error) {
	return &enc{}, nil
}

func newHost(t *testing.T, k *sink, c *clip) *session.Host {
	img := &session.Image{Width: 64, Height: 48, Stride: 256, BGRA: make([]byte, 256*48)}
	return session.NewHost(&src{img: img}, k, session.HostOptions{
		Password: "pw123456", AllowControl: true, AllowClipboard: true, Clipboard: c,
		Video: encF{}, Codec: "auto", NoUDP: true,
	})
}

// --- recording listener -----------------------------------------------------

type rec struct {
	mu     sync.Mutex
	states []int
	msgs   []string
	format [3]int
	videos int
	keyAU  int
	screen [3]int
	logs   []string
}

func (r *rec) OnState(s int, m string) {
	r.mu.Lock()
	r.states = append(r.states, s)
	r.msgs = append(r.msgs, m)
	r.mu.Unlock()
}
func (r *rec) OnScreen(w, h, m int)       { r.mu.Lock(); r.screen = [3]int{w, h, m}; r.mu.Unlock() }
func (r *rec) OnVideoFormat(c, w, h int)  { r.mu.Lock(); r.format = [3]int{c, w, h}; r.mu.Unlock() }
func (r *rec) OnCursor(nx, ny, shape int) {}
func (r *rec) OnClipboard(t string)       {}
func (r *rec) OnLog(m string)             { r.mu.Lock(); r.logs = append(r.logs, m); r.mu.Unlock() }
func (r *rec) OnVideo(d []byte, key bool) {
	r.mu.Lock()
	r.videos++
	if key {
		r.keyAU++
	}
	r.mu.Unlock()
}
func (r *rec) last() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.states) == 0 {
		return 0
	}
	return r.states[len(r.states)-1]
}

func waitFor(t *testing.T, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if f() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func exercise(t *testing.T, s *Session, r *rec, k *sink, c *clip) {
	waitFor(t, "connected", func() bool { return r.last() == StateConnected })
	waitFor(t, "key frame", func() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.keyAU > 0 })
	r.mu.Lock()
	if r.format != [3]int{CodecH264, 64, 48} {
		t.Errorf("format = %v", r.format)
	}
	if r.screen[0] != 64 || r.screen[2] != 1 {
		t.Errorf("screen = %v", r.screen)
	}
	r.mu.Unlock()

	s.TypeText("aB1 ")
	waitFor(t, "keys", func() bool { got, _ := k.snapshot(); return strings.Contains(got, "A\x10B1 ") })
	s.Click(0, 1000, 1000)
	waitFor(t, "click", func() bool { _, n := k.snapshot(); return n >= 2 })
	s.TypeText("你好，世界")
	waitFor(t, "paste", func() bool { tx, _ := c.Text(); return tx == "你好，世界" })
	waitFor(t, "ctrl+v", func() bool { got, _ := k.snapshot(); return strings.HasSuffix(got, "\x11V") })
	if st := s.StatsText(); !strings.Contains(st, "64x48") {
		t.Logf("stats: %s", st)
	}
	s.Close()
	waitFor(t, "closed", func() bool { return r.last() == StateClosed })
}

func TestLAN(t *testing.T) {
	k, c := &sink{}, &clip{}
	h := newHost(t, k, c)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go h.Serve(ln)

	r := &rec{}
	s := NewSession(r)
	o := NewOptions()
	o.DeviceName = "test-phone"
	s.Connect(ln.Addr().String(), "pw123456", o)
	exercise(t, s, r, k, c)
	if s.Path() != "局域网直连" {
		t.Errorf("path %q", s.Path())
	}
}

func TestWrongPassword(t *testing.T) {
	h := newHost(t, &sink{}, &clip{})
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	go h.Serve(ln)
	r := &rec{}
	NewSession(r).Connect(ln.Addr().String(), "wrong", nil)
	waitFor(t, "closed", func() bool { return r.last() == StateClosed })
	t.Logf("message: %s", r.msgs[len(r.msgs)-1])
}

func TestRelayByID(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	pc, _ := net.ListenPacket("udp", addr)
	srv := &transport.Server{}
	go srv.Serve(ln)
	go transport.ServeSTUN(pc)
	defer ln.Close()
	defer pc.Close()

	token := "0123456789abcdef0123456789abcdef"
	hl, err := transport.Listen(transport.Config{Mode: transport.ModeAuto, Server: addr, Room: "123456789", Token: token}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer hl.Close()
	waitFor(t, "host online", hl.Online)
	k, c := &sink{}, &clip{}
	go newHost(t, k, c).Serve(hl)

	r := &rec{}
	s := NewSession(r)
	o := NewOptions()
	o.Mode, o.Server, o.Token = "relay", addr, token
	s.Connect("123 456 789", "pw123456", o)
	exercise(t, s, r, k, c)
	if s.Path() != "服务器中转" {
		t.Errorf("path %q", s.Path())
	}
}

func TestPeerHelpers(t *testing.T) {
	if k, _ := ParsePeerKind("192.168.1.5"); k != "lan" {
		t.Error(k)
	}
	if k, _ := ParsePeerKind("503 465 471"); k != "id" {
		t.Error(k)
	}
	if !isKeyAU([]byte{0, 0, 1, 0x65}, CodecH264) || isKeyAU([]byte{0, 0, 1, 0x41}, CodecH264) {
		t.Error("h264 key detection")
	}
	if !isKeyAU([]byte{0, 0, 1, 19 << 1, 1}, CodecH265) {
		t.Error("h265 key detection")
	}
}
