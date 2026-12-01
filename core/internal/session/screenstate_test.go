package session

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestScreenStateTrackerReportsChangesOnly(t *testing.T) {
	var tr screenStateTracker
	t0 := time.Unix(1000, 0)
	if st, ch := tr.next(t0, ScreenNormal, false); st != ScreenNormal || ch {
		t.Fatalf("normal at start must not be sent: %v %v", st, ch)
	}
	if st, ch := tr.next(t0, ScreenLocked, true); st != ScreenLocked || !ch {
		t.Fatalf("locked not reported: %v %v", st, ch)
	}
	if _, ch := tr.next(t0.Add(time.Second), ScreenLocked, true); ch {
		t.Fatal("same state sent twice")
	}
	if st, ch := tr.next(t0.Add(2*time.Second), ScreenNormal, false); st != ScreenNormal || !ch {
		t.Fatalf("recovery not reported: %v %v", st, ch)
	}
}

func TestScreenStateTrackerFailGrace(t *testing.T) {
	var tr screenStateTracker
	t0 := time.Unix(1000, 0)
	if _, ch := tr.next(t0, ScreenNormal, true); ch {
		t.Fatal("a single failed capture must not be reported")
	}
	if _, ch := tr.next(t0.Add(screenFailGrace/2), ScreenNormal, true); ch {
		t.Fatal("reported before the grace period")
	}
	if st, ch := tr.next(t0.Add(screenFailGrace), ScreenNormal, true); st != ScreenCaptureFailed || !ch {
		t.Fatalf("lasting failure not reported: %v %v", st, ch)
	}
	if st, ch := tr.next(t0.Add(screenFailGrace*2), ScreenNormal, false); st != ScreenNormal || !ch {
		t.Fatalf("recovery: %v %v", st, ch)
	}
}

func TestScreenStateTexts(t *testing.T) {
	for _, st := range []ScreenState{ScreenLocked, ScreenDisplayOff, ScreenCaptureFailed} {
		if ScreenStateText(st) == "" || ScreenStateShort(st) == "" {
			t.Fatalf("state %d has no text", st)
		}
	}
	if ScreenStateText(ScreenNormal) != "" || ScreenStateShort(ScreenNormal) != "" {
		t.Fatal("normal must have no text")
	}
}

// lockableSource fails every capture while locked and reports the lock
// screen, like a normal user process on the Winlogon desktop; unlocking makes
// it a normal desktop again.
type lockableSource struct {
	fakeSource
	locked atomic.Bool
	woken  atomic.Int32
	off    atomic.Bool
}

func (l *lockableSource) Capture(maxWidth, monitor int) (*Image, error) {
	if l.locked.Load() {
		return nil, errors.New("抓屏失败 (BitBlt)")
	}
	return l.fakeSource.Capture(maxWidth, monitor)
}

func (l *lockableSource) ScreenState() ScreenState {
	switch {
	case l.locked.Load():
		return ScreenLocked
	case l.off.Load():
		return ScreenDisplayOff
	}
	return ScreenNormal
}

func (l *lockableSource) WakeDisplay() { l.woken.Add(1) }

func waitFor(t *testing.T, what string, d time.Duration, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if f() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// Before v1.19.1 a viewer connecting to a locked host (no system service)
// got nothing and showed 「正在接收画面」 forever. Now it is told why, and the
// picture starts by itself after unlocking.
func TestLockedHostReportsStateAndResumes(t *testing.T) {
	src := &lockableSource{fakeSource: fakeSource{img: testImage(320, 240)}}
	src.locked.Store(true)
	host := NewHost(src, &fakeSink{}, HostOptions{Password: "pw-123456", Logf: t.Logf})
	if err := host.Start("127.0.0.1:0"); err != nil {
		t.Fatalf("host start: %v", err)
	}
	defer host.Stop()
	client, err := Dial(host.Addr(), "pw-123456", ClientOptions{Logf: t.Logf})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	client.Start()

	waitFor(t, "locked state", 3*time.Second, func() bool { return client.ScreenState() == ScreenLocked })
	if client.FramesReceived() != 0 {
		t.Fatal("frames while locked")
	}
	src.locked.Store(false)
	waitFor(t, "first frame after unlock", 3*time.Second, func() bool { return client.FramesReceived() > 0 })
	waitFor(t, "normal state", 3*time.Second, func() bool { return client.ScreenState() == ScreenNormal })
}

// v1.21 fix (「被控端息屏后过一会就会被唤醒」): v1.19.1 woke a sleeping
// display every 30 seconds while any viewer was connected. Now the display
// is woken only when the viewer actually sends input, at most every
// wakeEvery, and never by a watch-only viewer.
func TestDisplayOffWokenOnlyByInput(t *testing.T) {
	src := &lockableSource{fakeSource: fakeSource{img: testImage(320, 240)}}
	src.off.Store(true)
	host := NewHost(src, &fakeSink{}, HostOptions{Password: "pw-123456", Logf: t.Logf, AllowControl: true})
	if err := host.Start("127.0.0.1:0"); err != nil {
		t.Fatalf("host start: %v", err)
	}
	defer host.Stop()
	client, err := Dial(host.Addr(), "pw-123456", ClientOptions{Logf: t.Logf})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	client.Start()
	waitFor(t, "display-off state", 3*time.Second, func() bool { return client.ScreenState() == ScreenDisplayOff })
	// The picture (GDI fallback / last frame) still flows.
	waitFor(t, "frames while display off", 3*time.Second, func() bool { return client.FramesReceived() > 0 })
	// An idle viewer never wakes it.
	time.Sleep(1500 * time.Millisecond)
	if n := src.woken.Load(); n != 0 {
		t.Fatalf("display woken %d times without input", n)
	}
	// Input wakes it, once per wakeEvery.
	client.SendMouseMove(100, 100)
	waitFor(t, "wake on input", 2*time.Second, func() bool { return src.woken.Load() == 1 })
	client.SendMouseMove(200, 200)
	client.SendKey(KeyEvent{Down: true, VK: 0x41, Scan: 0x1e})
	time.Sleep(300 * time.Millisecond)
	if n := src.woken.Load(); n != 1 {
		t.Fatalf("woken %d times, want 1 (rate limit)", n)
	}
	// Watch only: input is ignored and does not wake the display.
	host.SetViewOnly(true)
	time.Sleep(wakeEvery + 200*time.Millisecond)
	client.SendMouseMove(300, 300)
	time.Sleep(400 * time.Millisecond)
	if n := src.woken.Load(); n != 1 {
		t.Fatalf("watch-only input woke the display (%d)", n)
	}
	host.SetViewOnly(false)
	// Display on: input does not call the waker.
	src.off.Store(false)
	waitFor(t, "normal state", 3*time.Second, func() bool { return client.ScreenState() == ScreenNormal })
	client.SendMouseMove(400, 400)
	time.Sleep(400 * time.Millisecond)
	if n := src.woken.Load(); n != 1 {
		t.Fatalf("woken with the display on (%d)", n)
	}
}
