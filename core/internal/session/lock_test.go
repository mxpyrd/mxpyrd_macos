package session

import (
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

type lockRun struct {
	host   *Host
	client *Client
	locks  atomic.Int32
}

func startLock(t *testing.T, allowControl, lockOnDisc bool, fail bool) *lockRun {
	t.Helper()
	r := &lockRun{}
	opts := HostOptions{Password: "pw-123456", AllowControl: allowControl, LockOnDisconnect: lockOnDisc, Logf: t.Logf,
		LockScreen: func() (string, error) {
			r.locks.Add(1)
			if fail {
				return "", errors.New("测试失败")
			}
			return "fake", nil
		}}
	r.host = NewHost(&fakeSource{img: testImage(64, 64)}, &fakeSink{}, opts)
	if err := r.host.Start("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	c, err := Dial(r.host.Addr(), "pw-123456", ClientOptions{Logf: t.Logf})
	if err != nil {
		r.host.Stop()
		t.Fatal(err)
	}
	c.Start()
	r.client = c
	t.Cleanup(func() { c.Close(); r.host.Stop() })
	return r
}

func waitFeatures(t *testing.T, c *Client, want byte) {
	t.Helper()
	waitFor(t, "host features", 2*time.Second, func() bool {
		f, ok := c.HostFeatures()
		return ok && f == want
	})
}

func TestLockButtonCapability(t *testing.T) {
	r := startLock(t, true, false, false)
	waitFeatures(t, r.client, FeatureLock)
	r.client.LockScreen()
	waitFor(t, "lock", 2*time.Second, func() bool { return r.locks.Load() == 1 })
	// Watch only: the flag goes away and requests are refused.
	r.host.SetViewOnly(true)
	waitFeatures(t, r.client, 0)
	r.client.LockScreen()
	time.Sleep(300 * time.Millisecond)
	if n := r.locks.Load(); n != 1 {
		t.Fatalf("locked %d times while watch only", n)
	}
	r.host.SetViewOnly(false)
	waitFeatures(t, r.client, FeatureLock)
}

func TestLockNotOfferedWithoutControl(t *testing.T) {
	r := startLock(t, false, true, false)
	waitFeatures(t, r.client, 0)
	r.client.LockScreen()
	time.Sleep(300 * time.Millisecond)
	r.client.Close()
	time.Sleep(500 * time.Millisecond)
	if n := r.locks.Load(); n != 0 {
		t.Fatalf("watch-only viewer locked the host (%d)", n)
	}
}

func TestOldHostNoFeatures(t *testing.T) {
	host := NewHost(&fakeSource{img: testImage(64, 64)}, &fakeSink{}, HostOptions{Password: "pw-123456", AllowControl: true})
	if err := host.Start("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	defer host.Stop()
	c, err := Dial(host.Addr(), "pw-123456", ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Start()
	time.Sleep(400 * time.Millisecond)
	if _, ok := c.HostFeatures(); ok {
		t.Fatal("host without LockScreen sent features")
	}
}

func TestLockOnDisconnect(t *testing.T) {
	r := startLock(t, true, true, false)
	waitFeatures(t, r.client, FeatureLock)
	r.client.Close()
	waitFor(t, "lock after disconnect", 3*time.Second, func() bool { return r.locks.Load() == 1 })
}

func TestNoLockOnDisconnectWhenOff(t *testing.T) {
	r := startLock(t, true, false, false)
	waitFeatures(t, r.client, FeatureLock)
	r.client.Close()
	time.Sleep(800 * time.Millisecond)
	if n := r.locks.Load(); n != 0 {
		t.Fatalf("locked with lock_on_disconnect off (%d)", n)
	}
}

func TestNoLockWhenKickedOrStopped(t *testing.T) {
	r := startLock(t, true, true, false)
	waitFeatures(t, r.client, FeatureLock)
	r.host.Kick()
	time.Sleep(800 * time.Millisecond)
	if n := r.locks.Load(); n != 0 {
		t.Fatalf("locked after the local user kicked (%d)", n)
	}

	r2 := startLock(t, true, true, false)
	waitFeatures(t, r2.client, FeatureLock)
	r2.host.Stop()
	time.Sleep(800 * time.Millisecond)
	if n := r2.locks.Load(); n != 0 {
		t.Fatalf("locked when the host stopped (%d)", n)
	}
}

// File-only sessions never lock the host.
func TestNoLockAfterFileSession(t *testing.T) {
	r := startLock(t, true, true, false)
	waitFeatures(t, r.client, FeatureLock)
	fc, err := DialFiles(mustDial(t, r.host.Addr()), "pw-123456", FileClientOptions{})
	if err != nil {
		t.Fatalf("file dial: %v", err)
	}
	fc.Close()
	time.Sleep(800 * time.Millisecond)
	if n := r.locks.Load(); n != 0 {
		t.Fatalf("file session locked the host (%d)", n)
	}
}

func TestLockFailureReported(t *testing.T) {
	r := startLock(t, true, false, true)
	waitFeatures(t, r.client, FeatureLock)
	r.client.LockScreen()
	waitFor(t, "lock attempt", 2*time.Second, func() bool { return r.locks.Load() == 1 })
}

func TestNoWakeWithoutViewer(t *testing.T) {
	src := &lockableSource{fakeSource: fakeSource{img: testImage(64, 64)}}
	src.off.Store(true)
	host := NewHost(src, &fakeSink{}, HostOptions{Password: "pw-123456", AllowControl: true})
	if err := host.Start("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	defer host.Stop()
	time.Sleep(1200 * time.Millisecond)
	if n := src.woken.Load(); n != 0 {
		t.Fatalf("woken %d times with nobody connected", n)
	}
}

func mustDial(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	return c
}
