package session

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func approveHost(t *testing.T, decide func(req ApproveRequest) ApproveResult) (*Host, *fakeSink) {
	t.Helper()
	sink := &fakeSink{}
	host := NewHost(&fakeSource{img: testImage(64, 48)}, sink, HostOptions{
		Password: "pw-123456", AllowControl: true, Logf: t.Logf,
		RequireApproval: true, Approve: decide,
	})
	if err := host.Start("127.0.0.1:0"); err != nil {
		t.Fatalf("host start: %v", err)
	}
	t.Cleanup(host.Stop)
	return host, sink
}

func TestApprovalAccept(t *testing.T) {
	var got ApproveRequest
	host, _ := approveHost(t, func(req ApproveRequest) ApproveResult {
		got = req
		return ApproveAccept
	})
	var waited atomic.Bool
	var viewer atomic.Value
	host.opts.OnViewer = func(v ViewerInfo, remote string, connected bool) {
		if connected {
			viewer.Store(v)
		}
	}
	c, err := Dial(host.Addr(), "pw-123456", ClientOptions{
		Viewer:         ViewerInfo{ID: "123456789", Name: "PC-A"},
		OnWaitApproval: func() { waited.Store(true) },
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	c.Start()
	if !waited.Load() {
		t.Fatal("viewer was not told to wait")
	}
	if got.Viewer.ID != "123456789" || got.Viewer.Name != "PC-A" || got.Files {
		t.Fatalf("request %+v", got)
	}
	deadline := time.Now().Add(2 * time.Second)
	for viewer.Load() == nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if v, _ := viewer.Load().(ViewerInfo); v.ID != "123456789" {
		t.Fatalf("OnViewer got %+v", viewer.Load())
	}
}

func TestApprovalReject(t *testing.T) {
	host, _ := approveHost(t, func(req ApproveRequest) ApproveResult { return ApproveReject })
	_, err := Dial(host.Addr(), "pw-123456", ClientOptions{})
	if !errors.Is(err, ErrRejected) {
		t.Fatalf("got %v, want ErrRejected", err)
	}
	// Wrong password never reaches the prompt.
	called := false
	host2, _ := approveHost(t, func(req ApproveRequest) ApproveResult { called = true; return ApproveAccept })
	if _, err := Dial(host2.Addr(), "wrong-pass", ClientOptions{}); !errors.Is(err, ErrBadPassword) {
		t.Fatalf("got %v", err)
	}
	if called {
		t.Fatal("prompt shown for a wrong password")
	}
}

func TestApprovalTimeout(t *testing.T) {
	old := approveTimeout
	approveTimeout = 300 * time.Millisecond
	defer func() { approveTimeout = old }()
	closed := make(chan struct{})
	host, _ := approveHost(t, func(req ApproveRequest) ApproveResult {
		<-req.Cancel // the prompt is told to close
		close(closed)
		return ApproveAccept // too late, ignored
	})
	_, err := Dial(host.Addr(), "pw-123456", ClientOptions{})
	if !errors.Is(err, ErrApproveTimeout) {
		t.Fatalf("got %v, want ErrApproveTimeout", err)
	}
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("prompt was not cancelled")
	}
}

func TestApprovalOffKeepsOldBehaviour(t *testing.T) {
	called := false
	host, _ := approveHost(t, func(req ApproveRequest) ApproveResult { called = true; return ApproveReject })
	host.SetRequireApproval(false)
	c, err := Dial(host.Addr(), "pw-123456", ClientOptions{})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	c.Close()
	if called {
		t.Fatal("prompt shown although approval is off")
	}
}

func TestViewOnlyAndKick(t *testing.T) {
	host, sink := approveHost(t, func(req ApproveRequest) ApproveResult { return ApproveAccept })
	closed := make(chan error, 1)
	c, err := Dial(host.Addr(), "pw-123456", ClientOptions{OnClose: func(err error) { closed <- err }})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	c.Start()
	time.Sleep(200 * time.Millisecond)
	host.SetViewOnly(true)
	if !host.ViewOnly() {
		t.Fatal("not view only")
	}
	c.SendKey(KeyEvent{VK: 0x41, Down: true})
	time.Sleep(200 * time.Millisecond)
	if n := sink.countKeys(); n != 0 {
		t.Fatalf("view only still applied %d keys", n)
	}
	host.SetViewOnly(false)
	c.SendKey(KeyEvent{VK: 0x41, Down: true})
	deadline := time.Now().Add(2 * time.Second)
	for sink.countKeys() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if sink.countKeys() == 0 {
		t.Fatal("control not restored")
	}
	host.Kick()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("viewer not disconnected")
	}
}
