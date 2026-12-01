package session

import (
	"sync"
	"testing"
	"time"
)

type fakeClipboard struct {
	mu   sync.Mutex
	text string
	sets int
}

func (f *fakeClipboard) Text() (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.text, nil
}

func (f *fakeClipboard) SetText(text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.text = text
	f.sets++
	return nil
}

func (f *fakeClipboard) get() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.text
}

func (f *fakeClipboard) set(text string) {
	f.mu.Lock()
	f.text = text
	f.mu.Unlock()
}

func TestClipboardSync(t *testing.T) {
	local := &fakeClipboard{text: "hello"}
	var mu sync.Mutex
	var sent []string
	c := &clipboardSync{clip: local, send: func(text string) {
		mu.Lock()
		sent = append(sent, text)
		mu.Unlock()
	}}

	c.poll()
	if len(sent) != 1 || sent[0] != "hello" {
		t.Fatalf("first poll sent %v", sent)
	}

	// Unchanged clipboard must not be forwarded again.
	c.poll()
	if len(sent) != 1 {
		t.Fatalf("unchanged clipboard was forwarded again: %v", sent)
	}

	// Applying remote text must update the local clipboard...
	c.apply("world")
	if local.get() != "world" {
		t.Fatalf("apply did not set clipboard: %q", local.get())
	}
	// ...and must not be echoed back by the next poll.
	c.poll()
	if len(sent) != 1 {
		t.Fatalf("applied text was echoed back: %v", sent)
	}

	// A real local change is forwarded.
	local.set("third")
	c.poll()
	if len(sent) != 2 || sent[1] != "third" {
		t.Fatalf("new clipboard text not forwarded: %v", sent)
	}

	// Re-applying the same text is a no-op.
	sets := local.sets
	c.apply("third")
	if local.sets != sets {
		t.Fatal("applying identical text wrote the clipboard again")
	}
}

func TestClipboardSyncIgnoresEmptyAndOversized(t *testing.T) {
	local := &fakeClipboard{}
	sent := 0
	c := &clipboardSync{clip: local, send: func(string) { sent++ }}

	c.poll()
	if sent != 0 {
		t.Fatal("empty clipboard was forwarded")
	}

	local.set(string(make([]byte, maxClipboardText+1)))
	c.poll()
	if sent != 0 {
		t.Fatal("oversized clipboard was forwarded")
	}

	c.apply("")
	if local.sets != 0 {
		t.Fatal("empty remote text wrote the clipboard")
	}
	c.apply(string(make([]byte, maxClipboardText+1)))
	if local.sets != 0 {
		t.Fatal("oversized remote text wrote the clipboard")
	}
}

func TestHostClientClipboard(t *testing.T) {
	hostClip := &fakeClipboard{}
	clientClip := &fakeClipboard{}

	src := &fakeSource{img: testImage(64, 64)}
	host := NewHost(src, &fakeSink{}, HostOptions{
		Password:       "pw-123456",
		AllowControl:   true,
		AllowClipboard: true,
		Clipboard:      hostClip,
	})
	if err := host.Start("127.0.0.1:0"); err != nil {
		t.Fatalf("host start: %v", err)
	}
	defer host.Stop()

	client, err := Dial(host.Addr(), "pw-123456", ClientOptions{
		Clipboard:        clientClip,
		ClipboardEnabled: true,
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	client.Start()

	waitFor := func(what string, cond func() bool) {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("%s: host=%q client=%q", what, hostClip.get(), clientClip.get())
	}

	hostClip.set("from-host")
	waitFor("host to client", func() bool { return clientClip.get() == "from-host" })

	clientClip.set("from-client")
	waitFor("client to host", func() bool { return hostClip.get() == "from-client" })
}

func TestHostRejectsClipboardWhenDisabled(t *testing.T) {
	hostClip := &fakeClipboard{}
	clientClip := &fakeClipboard{text: "client-secret"}

	src := &fakeSource{img: testImage(64, 64)}
	host := NewHost(src, &fakeSink{}, HostOptions{
		Password:       "pw-123456",
		AllowClipboard: false,
		Clipboard:      hostClip,
	})
	if err := host.Start("127.0.0.1:0"); err != nil {
		t.Fatalf("host start: %v", err)
	}
	defer host.Stop()

	client, err := Dial(host.Addr(), "pw-123456", ClientOptions{
		Clipboard:        clientClip,
		ClipboardEnabled: true,
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	client.Start()

	time.Sleep(2 * time.Second)
	if hostClip.get() != "" {
		t.Fatalf("host accepted clipboard while disabled: %q", hostClip.get())
	}

	hostClip.set("host-secret")
	time.Sleep(2 * time.Second)
	if clientClip.get() != "client-secret" {
		t.Fatalf("host sent clipboard while disabled: %q", clientClip.get())
	}
}
