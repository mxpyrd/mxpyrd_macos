package session

import (
	"sync/atomic"
	"time"
)

// Remote lock (v1.21): the viewer's 「锁屏」 button locks the host's Windows
// session, and [host] lock_on_disconnect locks it when a viewer that could
// control it disconnects.
//
//	host -> viewer  MsgHostFeatures [version][flags]   at session start and
//	                                                   on every policy change
//	viewer -> host  MsgLockScreen   [version]
//
// MsgHostFeatures is the capability: hosts older than v1.21 never send it,
// so their viewers never show the button; older viewers ignore it.
const (
	MsgHostFeatures byte = 0x1E // host -> viewer
	MsgLockScreen   byte = 0x33 // viewer -> host

	featuresVersion = 1

	// FeatureLock: the host can lock its screen and this viewer may ask
	// (it controls the host).
	FeatureLock byte = 1 << 0
	// FeatureMobile (v1.30 / phone v0.4.0): the host is a phone; the viewer
	// shows back / home / recents buttons (sent as Esc / Home / Win keys).
	// Older viewers ignore the bit.
	FeatureMobile byte = 1 << 1
)

// LockScreenFunc locks the host's session. It returns how it was done (for
// the log) or an error.
type LockScreenFunc func() (string, error)

// SetLockOnDisconnect is [host] lock_on_disconnect.
func (h *Host) SetLockOnDisconnect(v bool) { h.lockOnDisc.Store(v) }

// LockOnDisconnect reports the setting.
func (h *Host) LockOnDisconnect() bool { return h.lockOnDisc.Load() }

func (h *Host) hostFeatures(hs *hostSession) byte {
	var f byte
	if h.opts.LockScreen != nil && h.canControl(hs) {
		f |= FeatureLock
	}
	if h.opts.Mobile {
		f |= FeatureMobile
	}
	return f
}

// sendFeatures tells the viewer the current feature flags when they changed.
func (h *Host) sendFeatures(hs *hostSession) {
	if h.opts.LockScreen == nil && !h.opts.Mobile {
		return
	}
	f := h.hostFeatures(hs)
	if f&FeatureLock != 0 {
		hs.couldControl.Store(true)
	}
	if prev := hs.featSent.Swap(int32(f) | 1<<8); prev == int32(f)|1<<8 {
		return
	}
	hs.sendCtrl(MsgHostFeatures, []byte{featuresVersion, f})
}

// refreshPolicy re-evaluates everything that depends on whether the viewer
// may control the host (allow_control, watch only, allow_privacy).
func (h *Host) refreshPolicy() {
	h.mu.Lock()
	hs := h.sess
	h.mu.Unlock()
	if hs == nil {
		return
	}
	h.sendFeatures(hs)
	h.refreshPrivacy()
}

func (h *Host) handleLockReq(hs *hostSession, payload []byte) {
	if len(payload) < 1 || payload[0] < 1 {
		return
	}
	if h.opts.LockScreen == nil || !h.canControl(hs) {
		hs.sendCtrl(MsgNotice, []byte("对方不允许远程锁屏（只看不控）"))
		return
	}
	h.lockNow("控制端请求锁屏", func(msg string) { hs.sendCtrl(MsgNotice, []byte(msg)) })
}

// lockNow locks the screen off the caller's goroutine.
func (h *Host) lockNow(why string, notify func(string)) {
	lock := h.opts.LockScreen
	go func() {
		how, err := lock()
		if err != nil {
			h.logf("%s：锁屏失败：%v", why, err)
			if notify != nil {
				notify("对方电脑锁屏失败：" + err.Error())
			}
			return
		}
		h.logf("%s：本机已锁屏（%s）", why, how)
		if notify != nil {
			notify("对方电脑已锁屏")
		}
	}()
}

// lockAfterSession runs when a desktop session ended: with
// lock_on_disconnect on, a viewer that could control this computer leaves
// it locked. Not when the local user ended it (断开 in the panel) or the
// host itself is stopping (program exit, switch to the temporary service).
func (h *Host) lockAfterSession(hs *hostSession) {
	if !h.lockOnDisc.Load() || h.opts.LockScreen == nil {
		return
	}
	if hs.kicked.Load() || h.isStopped() {
		return
	}
	if !hs.couldControl.Load() {
		return
	}
	h.lockNow("控制端已断开，按设置自动锁屏", nil)
}

// ---- viewer side ----

type clientFeatures struct {
	flags atomic.Int32 // -1 never told (host older than v1.21)
}

func (c *Client) handleHostFeatures(payload []byte) {
	if len(payload) < 2 || payload[0] < 1 {
		return
	}
	c.features.flags.Store(int32(payload[1]))
}

// HostFeatures returns the host's latest feature flags and whether it ever
// sent them.
func (c *Client) HostFeatures() (byte, bool) {
	v := c.features.flags.Load()
	if v < 0 {
		return 0, false
	}
	return byte(v), true
}

// LockScreen asks the host to lock its screen.
func (c *Client) LockScreen() {
	c.enqueueImportant(MsgLockScreen, []byte{featuresVersion})
}

// ---- display wake (v1.21 fix) ----

// wakeEvery rate-limits waking the host's display on viewer input.
const wakeEvery = 2 * time.Second

// wakeOnInput switches the host's display back on when the viewer actually
// sends input while it is off. v1.19.1 woke it every 30 seconds from the
// capture loop as long as a viewer was connected, so a host whose display
// went to sleep was woken again and again by an idle viewer.
func (h *Host) wakeOnInput(hs *hostSession) {
	if !hs.displayOff.Load() {
		return
	}
	w, ok := h.src.(DisplayWaker)
	if !ok {
		return
	}
	now := time.Now().UnixNano()
	last := hs.wokeAt.Load()
	if now-last < int64(wakeEvery) || !hs.wokeAt.CompareAndSwap(last, now) {
		return
	}
	h.logf("显示器已关闭，控制端有键鼠操作：唤醒显示器")
	w.WakeDisplay()
}
