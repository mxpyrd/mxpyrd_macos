package session

import (
	"sync"
	"time"
)

// Clipboard abstracts the local text clipboard. The Windows implementation is
// in internal/platform; tests use an in-memory fake.
type Clipboard interface {
	Text() (string, error)
	SetText(string) error
}

const (
	maxClipboardText      = 256 << 10
	clipboardPollInterval = 700 * time.Millisecond
)

// clipboardSync keeps the local clipboard and the remote one in sync. It only
// forwards text that actually changed and remembers what was applied last, so
// the two sides cannot echo the same value back and forth.
type clipboardSync struct {
	clip Clipboard
	mu   sync.Mutex
	last string
	send func(string)
	// onErr, when set, reports a failed write of peer text.
	onErr func(error)
}

// poll reads the local clipboard and forwards a change.
func (c *clipboardSync) poll() {
	if c == nil || c.clip == nil {
		return
	}
	text, err := c.clip.Text()
	if err != nil || text == "" || len(text) > maxClipboardText {
		return
	}

	c.mu.Lock()
	if text == c.last {
		c.mu.Unlock()
		return
	}
	c.last = text
	c.mu.Unlock()

	if c.send != nil {
		c.send(text)
	}
}

// apply writes text received from the peer into the local clipboard without
// echoing it back to the sender.
func (c *clipboardSync) apply(text string) {
	if c == nil || c.clip == nil || text == "" || len(text) > maxClipboardText {
		return
	}

	c.mu.Lock()
	if text == c.last {
		c.mu.Unlock()
		return
	}
	c.last = text
	c.mu.Unlock()

	if err := c.clip.SetText(text); err != nil && c.onErr != nil {
		c.onErr(err)
	}
}
