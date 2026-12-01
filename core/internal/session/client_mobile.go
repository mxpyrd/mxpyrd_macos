package session

// Additions for the mobile viewer (mxpy_rd_mobile). Kept in their own file so
// syncing the rest of this package from the desktop repo stays a plain copy.

// SendClipboardText puts text on the host's clipboard right away, without
// waiting for the local clipboard poll. The mobile app uses it to type text
// the key events cannot carry (Chinese, emoji): clipboard + Ctrl+V.
func (c *Client) SendClipboardText(text string) {
	if text == "" || len(text) > maxClipboardText {
		return
	}
	if c.clip != nil {
		c.clip.mu.Lock()
		c.clip.last = text
		c.clip.mu.Unlock()
	}
	c.enqueueImportant(MsgClipboard, []byte(text))
}
