package session

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakePrivacy struct {
	mu          sync.Mutex
	unsupported string
	noBlock     bool
	on, block   bool
	enables     int
	disables    int
	alive       int
	markers     []PrivacyMarker
	// src, when set, gets the markers painted into its picture while on
	// (a system that does not exclude the window from capture).
	leakInto  *fakeSource
	localExit bool
}

func (f *fakePrivacy) Supported() (bool, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.unsupported == "", f.unsupported
}
func (f *fakePrivacy) CanBlockInput() bool { return !f.noBlock }
func (f *fakePrivacy) Enable(block bool) error {
	f.mu.Lock()
	f.on, f.block, f.localExit = true, block, false
	f.enables++
	src, markers := f.leakInto, f.markers
	f.mu.Unlock()
	if src != nil {
		src.mu.Lock()
		img := cloneImage(src.img)
		for _, m := range markers {
			for y := m.Y - 8; y < m.Y+8; y++ {
				for x := m.X - 8; x < m.X+8; x++ {
					o := y*img.Stride + x*4
					img.BGRA[o], img.BGRA[o+1], img.BGRA[o+2] = m.B, m.G, m.R
				}
			}
		}
		src.img = img
		src.mu.Unlock()
	}
	return nil
}
func (f *fakePrivacy) Disable() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.on {
		f.disables++
	}
	f.on, f.block = false, false
}
func (f *fakePrivacy) Markers() []PrivacyMarker {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.markers
}
func (f *fakePrivacy) Alive() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.alive++
	return f.on
}
func (f *fakePrivacy) LocalExit() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.localExit
}
func (f *fakePrivacy) ExitKeyText() string { return "Ctrl+Alt+Shift+P" }

// pressExit simulates the local person pressing the exit key.
func (f *fakePrivacy) pressExit() {
	f.mu.Lock()
	f.on, f.block, f.localExit = false, false, true
	f.mu.Unlock()
}
func (f *fakePrivacy) state() (on, block bool, enables, disables, alive int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.on, f.block, f.enables, f.disables, f.alive
}

type privRun struct {
	host   *Host
	client *Client
	src    *fakeSource
	events chan [2]bool
	logs   chan string // the viewer's log lines
}

func startPrivacy(t *testing.T, p PrivacyScreen, allowControl, allowPrivacy bool) *privRun {
	t.Helper()
	r := &privRun{src: &fakeSource{img: testImage(320, 240)}, events: make(chan [2]bool, 16), logs: make(chan string, 256)}
	opts := HostOptions{Password: "pw-123456", AllowControl: allowControl, AllowPrivacy: allowPrivacy,
		Logf: t.Logf, OnPrivacy: func(on, block bool) { r.events <- [2]bool{on, block} }}
	if p != nil {
		opts.Privacy = p
	}
	if fp, ok := p.(*fakePrivacy); ok && fp.leakInto == nil && fp.markers != nil && fp.unsupported == "leak" {
		fp.unsupported = ""
		fp.leakInto = r.src
	}
	r.host = NewHost(r.src, &fakeSink{}, opts)
	if err := r.host.Start("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	c, err := Dial(r.host.Addr(), "pw-123456", ClientOptions{Logf: func(format string, args ...interface{}) {
		select {
		case r.logs <- fmt.Sprintf(format, args...):
		default:
		}
	}})
	if err != nil {
		r.host.Stop()
		t.Fatal(err)
	}
	c.Start()
	r.client = c
	t.Cleanup(func() {
		c.Close()
		r.host.Stop()
	})
	return r
}

func waitPrivacy(t *testing.T, c *Client, want PrivacyState, d time.Duration) PrivacyStatus {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if st := c.PrivacyStatus(); st.Answered && st.State == want {
			return st
		}
		time.Sleep(10 * time.Millisecond)
	}
	st := c.PrivacyStatus()
	t.Fatalf("privacy state answered=%v %d (%q), want %d", st.Answered, st.State, st.Reason, want)
	return st
}

func waitFake(t *testing.T, f *fakePrivacy, on bool, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if o, _, _, _, _ := f.state(); o == on {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("privacy windows on=%v, want %v", !on, on)
}

func TestPrivacyStateCodec(t *testing.T) {
	b := encodePrivacyState(PrivacyUnsupported, privacyFlagCanBlock, "需要 Windows 10 2004")
	st, fl, why, ok := decodePrivacyState(b)
	if !ok || st != PrivacyUnsupported || fl != privacyFlagCanBlock || why != "需要 Windows 10 2004" {
		t.Fatalf("got %v %d %d %q", ok, st, fl, why)
	}
	if _, _, _, ok := decodePrivacyState([]byte{1, 0}); ok {
		t.Fatal("short payload accepted")
	}
	if _, _, _, ok := decodePrivacyState([]byte{0, 0, 0}); ok {
		t.Fatal("version 0 accepted")
	}
}

func TestPrivacyOnBlockOff(t *testing.T) {
	f := &fakePrivacy{}
	r := startPrivacy(t, f, true, true)
	st := waitPrivacy(t, r.client, PrivacyOff, 2*time.Second)
	if !st.CanBlock || st.Blocking {
		t.Fatalf("initial status %+v", st)
	}
	r.client.SetPrivacy(true, false)
	st = waitPrivacy(t, r.client, PrivacyOn, 2*time.Second)
	if st.Blocking {
		t.Fatal("blocking without asking")
	}
	if on, block, _, _, _ := f.state(); !on || block {
		t.Fatalf("fake on=%v block=%v", on, block)
	}
	if ev := <-r.events; ev != [2]bool{true, false} {
		t.Fatalf("OnPrivacy %v", ev)
	}
	// Switch on local input blocking while on.
	r.client.SetPrivacy(true, true)
	deadline := time.Now().Add(2 * time.Second)
	for !r.client.PrivacyStatus().Blocking && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if on, block, _, _, _ := f.state(); !on || !block {
		t.Fatalf("fake on=%v block=%v after block request", on, block)
	}
	if on, block := r.host.PrivacyActive(); !on || !block {
		t.Fatalf("PrivacyActive %v %v", on, block)
	}
	r.client.SetPrivacy(false, false)
	waitPrivacy(t, r.client, PrivacyOff, 2*time.Second)
	waitFake(t, f, false, time.Second)
	if _, _, _, _, alive := f.state(); alive == 0 {
		t.Fatal("Alive never called while on")
	}
}

func TestPrivacyEndsOnDisconnect(t *testing.T) {
	f := &fakePrivacy{}
	r := startPrivacy(t, f, true, true)
	waitPrivacy(t, r.client, PrivacyOff, 2*time.Second)
	r.client.SetPrivacy(true, true)
	waitFake(t, f, true, 2*time.Second)
	r.client.Close()
	waitFake(t, f, false, 3*time.Second)
}

func TestPrivacyEndsOnHostStop(t *testing.T) {
	f := &fakePrivacy{}
	r := startPrivacy(t, f, true, true)
	waitPrivacy(t, r.client, PrivacyOff, 2*time.Second)
	r.client.SetPrivacy(true, false)
	waitFake(t, f, true, 2*time.Second)
	r.host.Stop()
	waitFake(t, f, false, 3*time.Second)
}

func TestPrivacyDeniedThenAllowed(t *testing.T) {
	f := &fakePrivacy{}
	r := startPrivacy(t, f, true, false)
	waitPrivacy(t, r.client, PrivacyDenied, 2*time.Second)
	r.client.SetPrivacy(true, false)
	time.Sleep(300 * time.Millisecond)
	if _, _, en, _, _ := f.state(); en != 0 {
		t.Fatal("enabled although not allowed")
	}
	r.host.SetAllowPrivacy(true)
	waitPrivacy(t, r.client, PrivacyOff, 2*time.Second)
	r.client.SetPrivacy(true, false)
	waitPrivacy(t, r.client, PrivacyOn, 2*time.Second)
	// The host's user forbids it while on: off at once.
	r.host.SetAllowPrivacy(false)
	waitPrivacy(t, r.client, PrivacyDenied, 2*time.Second)
	waitFake(t, f, false, time.Second)
}

func TestPrivacyViewOnlyAndNoControl(t *testing.T) {
	f := &fakePrivacy{}
	r := startPrivacy(t, f, true, true)
	waitPrivacy(t, r.client, PrivacyOff, 2*time.Second)
	r.client.SetPrivacy(true, false)
	waitFake(t, f, true, 2*time.Second)
	r.host.SetViewOnly(true)
	waitPrivacy(t, r.client, PrivacyDenied, 2*time.Second)
	waitFake(t, f, false, time.Second)
	r.host.SetViewOnly(false)
	waitPrivacy(t, r.client, PrivacyOff, 2*time.Second)
	r.host.SetAllowControl(false)
	waitPrivacy(t, r.client, PrivacyDenied, 2*time.Second)

	f2 := &fakePrivacy{}
	r2 := startPrivacy(t, f2, false, true)
	waitPrivacy(t, r2.client, PrivacyDenied, 2*time.Second)
}

func TestPrivacyUnsupportedAndNoBlock(t *testing.T) {
	f := &fakePrivacy{unsupported: "需要 Windows 10 2004（19041）及以上"}
	r := startPrivacy(t, f, true, true)
	st := waitPrivacy(t, r.client, PrivacyUnsupported, 2*time.Second)
	if !strings.Contains(st.Reason, "2004") {
		t.Fatalf("reason %q", st.Reason)
	}
	r.client.SetPrivacy(true, false)
	time.Sleep(300 * time.Millisecond)
	if _, _, en, _, _ := f.state(); en != 0 {
		t.Fatal("enabled on an unsupported system")
	}

	f2 := &fakePrivacy{noBlock: true}
	r2 := startPrivacy(t, f2, true, true)
	st = waitPrivacy(t, r2.client, PrivacyOff, 2*time.Second)
	if st.CanBlock {
		t.Fatal("CanBlock without support")
	}
	r2.client.SetPrivacy(true, true)
	st = waitPrivacy(t, r2.client, PrivacyOn, 2*time.Second)
	if _, block, _, _, _ := f2.state(); block || st.Blocking {
		t.Fatal("blocking although not supported")
	}
}

// A system that captures the black window: the host sees its markers in the
// picture, turns it off and reports it unsupported.
func TestPrivacyLeakDetected(t *testing.T) {
	f := &fakePrivacy{unsupported: "leak", markers: []PrivacyMarker{
		{X: 16, Y: 16, R: 0x2a, G: 0x05, B: 0x47},
		{X: 48, Y: 16, R: 0x05, G: 0x3d, B: 0x29},
	}}
	r := startPrivacy(t, f, true, true)
	waitPrivacy(t, r.client, PrivacyOff, 2*time.Second)
	r.client.SetPrivacy(true, false)
	st := waitPrivacy(t, r.client, PrivacyUnsupported, 4*time.Second)
	if !strings.Contains(st.Reason, "抓取") {
		t.Fatalf("reason %q", st.Reason)
	}
	waitFake(t, f, false, time.Second)
}

// No leak: markers painted by the fake are never in the picture.
func TestPrivacyNoLeakStaysOn(t *testing.T) {
	f := &fakePrivacy{markers: []PrivacyMarker{
		{X: 16, Y: 16, R: 0x2a, G: 0x05, B: 0x47},
		{X: 48, Y: 16, R: 0x05, G: 0x3d, B: 0x29},
	}}
	r := startPrivacy(t, f, true, true)
	waitPrivacy(t, r.client, PrivacyOff, 2*time.Second)
	r.client.SetPrivacy(true, false)
	waitPrivacy(t, r.client, PrivacyOn, 2*time.Second)
	time.Sleep(1200 * time.Millisecond)
	if st := r.client.PrivacyStatus(); st.State != PrivacyOn {
		t.Fatalf("state %d (%q)", st.State, st.Reason)
	}
}

func TestPrivacyOldHost(t *testing.T) {
	r := startPrivacy(t, nil, true, true)
	time.Sleep(500 * time.Millisecond)
	if r.client.PrivacyStatus().Answered {
		t.Fatal("host without privacy support announced it")
	}
}

func TestPrivacyCheckFrameScaled(t *testing.T) {
	h := &Host{opts: HostOptions{Privacy: &fakePrivacy{}}}
	hs := &hostSession{stop: make(chan struct{}), ctrl: make(chan ctrlMsg, 8)}
	hs.priv.on = true
	hs.priv.since = time.Now().Add(-time.Second)
	h.opts.Privacy.(*fakePrivacy).markers = []PrivacyMarker{{X: 2000 + 16, Y: 16, R: 200, G: 10, B: 50}}
	// Second monitor at x=2000, 1920 wide, captured at half size.
	img := &Image{Width: 960, Height: 540, Stride: 960 * 4, BGRA: make([]byte, 960*540*4)}
	o := 8*img.Stride + 8*4
	img.BGRA[o], img.BGRA[o+1], img.BGRA[o+2] = 50, 10, 200
	h.privacyCheckFrame(hs, img, 2000, 0, 1920, 1080)
	if hs.priv.leaks != 1 {
		t.Fatalf("leaks %d", hs.priv.leaks)
	}
	// A frame of another area does not count either way.
	h.privacyCheckFrame(hs, img, 0, 0, 1920, 1080)
	if hs.priv.leaks != 1 {
		t.Fatalf("leaks %d after unrelated frame", hs.priv.leaks)
	}
}

// The person at the host presses the exit key: the viewer is told and the
// state goes back to off; the viewer may turn it on again.
func TestPrivacyLocalExitKey(t *testing.T) {
	f := &fakePrivacy{}
	r := startPrivacy(t, f, true, true)
	logs := r.logs
	waitPrivacy(t, r.client, PrivacyOff, 2*time.Second)
	r.client.SetPrivacy(true, true)
	waitPrivacy(t, r.client, PrivacyOn, 2*time.Second)
	f.pressExit()
	waitPrivacy(t, r.client, PrivacyOff, 3*time.Second)
	if on, _ := r.host.PrivacyActive(); on {
		t.Fatal("host still thinks privacy is on")
	}
	deadline := time.After(2 * time.Second)
	for found := false; !found; {
		select {
		case l := <-logs:
			found = strings.Contains(l, "本机用户按快捷键退出了隐私屏")
		case <-deadline:
			t.Fatal("viewer not told about the local exit")
		}
	}
	r.client.SetPrivacy(true, false)
	waitPrivacy(t, r.client, PrivacyOn, 2*time.Second)
}
