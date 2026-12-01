package session

import (
	"sync"
	"sync/atomic"
	"time"
)

// Privacy screen (v1.21, 隐私屏).
//
// While a viewer controls the host it may black out the host's physical
// monitors: the host shows a black window (「正在被远程协助，屏幕已隐藏」)
// over every monitor, excluded from screen capture, so the viewer still sees
// the real desktop. Optionally the host's local keyboard and mouse are
// blocked too (the viewer's injected input still works).
//
//	host -> viewer  MsgPrivacyState [version][state][flags][reason UTF-8...]
//	                at the start of every session and on every change
//	viewer -> host  MsgPrivacyReq   [version][on 0/1][block local input 0/1]
//
// The first MsgPrivacyState is the capability: a host older than v1.21 never
// sends it, so its viewers never show the toolbar button, and older viewers
// ignore the message.
const (
	MsgPrivacyState byte = 0x1D // host -> viewer
	MsgPrivacyReq   byte = 0x32 // viewer -> host

	privacyVersion = 1
)

// PrivacyState is the host's privacy screen state.
type PrivacyState byte

const (
	// PrivacyOff: available, currently off.
	PrivacyOff PrivacyState = 0
	// PrivacyOn: the host's monitors are black.
	PrivacyOn PrivacyState = 1
	// PrivacyDenied: the host's user does not allow it, or this viewer may
	// not control the host (watch only). The viewer hides its button.
	PrivacyDenied PrivacyState = 2
	// PrivacyUnsupported: the host cannot do it (older Windows, or the
	// black window showed up in the captured picture); the reason says why.
	PrivacyUnsupported PrivacyState = 3
)

// Privacy flags in MsgPrivacyState.
const (
	privacyFlagCanBlock = 1 << 0 // the host can block its local input
	privacyFlagBlocking = 1 << 1 // local input is blocked right now
)

// PrivacyMarker is a small square of a known colour that the privacy window
// paints at a known place (virtual desktop coordinates, centre of the
// square). If the captured picture ever shows it, the window is not
// excluded from capture and the viewer would see black: the host turns the
// privacy screen off and reports it as unsupported.
type PrivacyMarker struct {
	X, Y    int
	R, G, B byte
}

// PrivacyScreen is the platform part (platform.PrivacyScreen on Windows).
type PrivacyScreen interface {
	// Supported reports whether this computer can do it, with the reason
	// when not (shown to the viewer).
	Supported() (bool, string)
	// CanBlockInput reports whether local input blocking is available.
	CanBlockInput() bool
	// Enable shows the black windows (or updates the input blocking when
	// they are up already). It returns once they are on screen.
	Enable(blockInput bool) error
	// Disable removes them and unblocks local input. Safe to call twice.
	Disable()
	// Markers returns the marker squares of the windows on screen.
	Markers() []PrivacyMarker
	// Alive must be called at least every few seconds while enabled; the
	// windows remove themselves when it stops (a hung host must never
	// leave the screen black). It returns false when they are gone.
	Alive() bool
	// LocalExit reports whether the windows went away because the local
	// person pressed the exit key ([host] privacy_exit_key).
	LocalExit() bool
	// ExitKeyText is that key, for messages.
	ExitKeyText() string
}

// privacyHost is the per-session privacy state on the host.
type privacyHost struct {
	op       sync.Mutex // serialises privacySet
	mu       sync.Mutex
	on       bool
	block    bool
	since    time.Time // when the windows came up
	broken   string    // set when the check found the window in the picture
	leaks    int       // consecutive frames that showed the markers
	sent     []byte    // last MsgPrivacyState payload
	stopBeat chan struct{}
}

// privacyCheckDelay is how long after the windows come up the captured
// picture starts being checked for the markers (painting and composition
// take a frame or two).
const privacyCheckDelay = 400 * time.Millisecond

// privacyBeatEvery and privacyViewerSilence: the windows are kept alive only
// while the viewer is heard from (it pings every 2 seconds).
const (
	privacyBeatEvery     = time.Second
	privacyViewerSilence = 8 * time.Second
)

// SetAllowPrivacy is the host's 「允许对方开启隐私屏」 setting; turning it
// off ends a privacy screen that is on.
func (h *Host) SetAllowPrivacy(v bool) {
	h.allowPrivacy.Store(v)
	h.refreshPrivacy()
}

// AllowPrivacy reports the setting.
func (h *Host) AllowPrivacy() bool { return h.allowPrivacy.Load() }

// PrivacyActive reports whether the host's monitors are currently black and
// whether local input is blocked.
func (h *Host) PrivacyActive() (on, block bool) {
	h.mu.Lock()
	hs := h.sess
	h.mu.Unlock()
	if hs == nil {
		return false, false
	}
	hs.priv.mu.Lock()
	defer hs.priv.mu.Unlock()
	return hs.priv.on, hs.priv.on && hs.priv.block
}

// refreshPrivacy re-evaluates the current session after a policy change
// (allow_privacy, allow_control, watch only).
func (h *Host) refreshPrivacy() {
	h.mu.Lock()
	hs := h.sess
	h.mu.Unlock()
	if hs == nil {
		return
	}
	if !h.privacyAllowed(hs) {
		h.privacySet(hs, false, false, "")
	}
	h.sendPrivacyState(hs)
}

func (h *Host) privacyAllowed(hs *hostSession) bool {
	return h.allowPrivacy.Load() && h.canControl(hs)
}

// privacyStatus is what the viewer is told.
func (h *Host) privacyStatus(hs *hostSession) (PrivacyState, byte, string) {
	p := h.opts.Privacy
	if p == nil {
		return PrivacyUnsupported, 0, "对方的程序不支持隐私屏"
	}
	if !h.privacyAllowed(hs) {
		return PrivacyDenied, 0, ""
	}
	if ok, why := p.Supported(); !ok {
		return PrivacyUnsupported, 0, why
	}
	var flags byte
	if p.CanBlockInput() {
		flags |= privacyFlagCanBlock
	}
	hs.priv.mu.Lock()
	defer hs.priv.mu.Unlock()
	if hs.priv.broken != "" {
		return PrivacyUnsupported, flags, hs.priv.broken
	}
	if hs.priv.on {
		if hs.priv.block {
			flags |= privacyFlagBlocking
		}
		return PrivacyOn, flags, ""
	}
	return PrivacyOff, flags, ""
}

func encodePrivacyState(st PrivacyState, flags byte, reason string) []byte {
	b := []byte{privacyVersion, byte(st), flags}
	return append(b, reason...)
}

func decodePrivacyState(b []byte) (PrivacyState, byte, string, bool) {
	if len(b) < 3 || b[0] < 1 {
		return 0, 0, "", false
	}
	return PrivacyState(b[1]), b[2], string(b[3:]), true
}

// sendPrivacyState tells the viewer the current state when it changed.
func (h *Host) sendPrivacyState(hs *hostSession) {
	st, flags, reason := h.privacyStatus(hs)
	payload := encodePrivacyState(st, flags, reason)
	hs.priv.mu.Lock()
	same := string(hs.priv.sent) == string(payload)
	if !same {
		hs.priv.sent = payload
	}
	hs.priv.mu.Unlock()
	if !same {
		hs.sendCtrl(MsgPrivacyState, payload)
	}
}

func (h *Host) handlePrivacyReq(hs *hostSession, payload []byte) {
	if len(payload) < 3 || payload[0] < 1 {
		return
	}
	on, block := payload[1] != 0, payload[2] != 0
	if on {
		st, _, reason := h.privacyStatus(hs)
		switch st {
		case PrivacyDenied:
			hs.sendCtrl(MsgNotice, []byte("对方不允许开启隐私屏"))
			h.sendPrivacyState(hs)
			return
		case PrivacyUnsupported:
			hs.sendCtrl(MsgNotice, []byte("对方无法开启隐私屏："+reason))
			h.sendPrivacyState(hs)
			return
		}
		if block && !h.opts.Privacy.CanBlockInput() {
			block = false
		}
	}
	h.privacySet(hs, on, block, "")
	h.sendPrivacyState(hs)
}

// privacySet turns the privacy screen on or off for the session. broken,
// when set, is the reason it was turned off on its own and stays
// unavailable for the rest of the session.
func (h *Host) privacySet(hs *hostSession, on, block bool, broken string) {
	p := h.opts.Privacy
	if p == nil {
		return
	}
	hs.priv.op.Lock()
	defer hs.priv.op.Unlock()
	hs.priv.mu.Lock()
	wasOn, wasBlock := hs.priv.on, hs.priv.block
	if broken != "" {
		hs.priv.broken = broken
	}
	if !on {
		if !wasOn {
			hs.priv.mu.Unlock()
			return
		}
		hs.priv.on, hs.priv.block = false, false
		if hs.priv.stopBeat != nil {
			close(hs.priv.stopBeat)
			hs.priv.stopBeat = nil
		}
		hs.priv.mu.Unlock()
		p.Disable()
		if broken != "" {
			h.logf("隐私屏已自动关闭：%s", broken)
			hs.sendCtrl(MsgNotice, []byte("对方的隐私屏已自动关闭："+broken))
		} else {
			h.logf("隐私屏已关闭，本机屏幕恢复显示")
		}
		h.notifyPrivacy(false, false)
		return
	}
	if wasOn && wasBlock == block {
		hs.priv.mu.Unlock()
		return
	}
	hs.priv.mu.Unlock()

	if err := p.Enable(block); err != nil {
		h.logf("开启隐私屏失败：%v", err)
		hs.sendCtrl(MsgNotice, []byte("对方开启隐私屏失败："+err.Error()))
		return
	}
	hs.priv.mu.Lock()
	if !wasOn {
		hs.priv.since = time.Now()
		hs.priv.leaks = 0
		stop := make(chan struct{})
		hs.priv.stopBeat = stop
		go h.privacyBeat(hs, stop)
	}
	hs.priv.on, hs.priv.block = true, block
	hs.priv.mu.Unlock()
	switch {
	case !wasOn && block:
		h.logf("控制端开启了隐私屏：本机屏幕已隐藏，本机键盘鼠标已屏蔽（Ctrl+Alt+Del 不受影响）")
	case !wasOn:
		h.logf("控制端开启了隐私屏：本机屏幕已隐藏")
	case block:
		h.logf("隐私屏：本机键盘鼠标已屏蔽")
	default:
		h.logf("隐私屏：本机键盘鼠标已恢复")
	}
	h.notifyPrivacy(true, block)
}

func (h *Host) notifyPrivacy(on, block bool) {
	if h.opts.OnPrivacy != nil {
		h.opts.OnPrivacy(on, block)
	}
}

// privacyBeat keeps the windows alive while the session runs and the viewer
// is heard from.
func (h *Host) privacyBeat(hs *hostSession, stop chan struct{}) {
	t := time.NewTicker(privacyBeatEvery)
	defer t.Stop()
	h.opts.Privacy.Alive()
	for {
		select {
		case <-stop:
			return
		case <-hs.stop:
			return
		case <-t.C:
			if time.Since(time.Unix(0, hs.lastRead.Load())) >= privacyViewerSilence {
				continue
			}
			if !h.opts.Privacy.Alive() {
				p := h.opts.Privacy
				local := p.LocalExit()
				go func() {
					h.privacySet(hs, false, false, "")
					if local {
						// The person at this computer used the exit key.
						h.logf("本机用户按 %s 退出了隐私屏", p.ExitKeyText())
						hs.sendCtrl(MsgNotice, []byte("对方本机用户按快捷键退出了隐私屏（"+p.ExitKeyText()+"）"))
					} else {
						// The windows removed themselves (no heartbeat).
						hs.sendCtrl(MsgNotice, []byte("对方的隐私屏因长时间没有响应已自动移除，可重新开启"))
					}
					h.sendPrivacyState(hs)
				}()
				return
			}
		}
	}
}

// privacyCheckFrame looks for the marker squares in a captured picture
// (frame covers the virtual desktop area sx,sy,sw,sh). Two frames in a row
// showing them mean the black window is being captured: turn it off.
func (h *Host) privacyCheckFrame(hs *hostSession, img *Image, sx, sy, sw, sh int) {
	if img == nil || sw <= 0 || sh <= 0 {
		return
	}
	hs.priv.mu.Lock()
	if !hs.priv.on || time.Since(hs.priv.since) < privacyCheckDelay {
		hs.priv.mu.Unlock()
		return
	}
	hs.priv.mu.Unlock()
	// Fresh every frame: the windows are rebuilt when monitors change.
	markers := h.opts.Privacy.Markers()

	seen, checked := 0, 0
	for _, m := range markers {
		if m.X < sx || m.Y < sy || m.X >= sx+sw || m.Y >= sy+sh {
			continue
		}
		px := (m.X - sx) * img.Width / sw
		py := (m.Y - sy) * img.Height / sh
		if px < 0 || py < 0 || px >= img.Width || py >= img.Height {
			continue
		}
		off := py*img.Stride + px*4
		if off+3 > len(img.BGRA) {
			continue
		}
		checked++
		if near(img.BGRA[off+2], m.R) && near(img.BGRA[off+1], m.G) && near(img.BGRA[off], m.B) {
			seen++
		}
	}
	if checked == 0 {
		return
	}
	hs.priv.mu.Lock()
	if seen == checked {
		hs.priv.leaks++
	} else {
		hs.priv.leaks = 0
	}
	leaking := hs.priv.leaks >= 2
	hs.priv.mu.Unlock()
	if leaking {
		h.privacySet(hs, false, false, "黑屏窗口出现在了抓取的画面里（本机系统不支持把窗口排除在抓屏之外，需要 Windows 10 2004 及以上）")
		h.sendPrivacyState(hs)
	}
}

func near(a, b byte) bool {
	d := int(a) - int(b)
	return d >= -6 && d <= 6
}

// endPrivacy runs when the session ends.
func (h *Host) endPrivacy(hs *hostSession) {
	h.privacySet(hs, false, false, "")
}

// ---- viewer side ----

// PrivacyStatus is what the viewer shows about the host's privacy screen.
type PrivacyStatus struct {
	Answered bool // the host is v1.21 or later
	State    PrivacyState
	CanBlock bool
	Blocking bool
	Reason   string
}

type clientPrivacy struct {
	mu sync.Mutex
	st PrivacyStatus
	n  atomic.Uint32 // updates received, for tests
}

func (c *Client) handlePrivacyState(payload []byte) {
	st, flags, reason, ok := decodePrivacyState(payload)
	if !ok {
		return
	}
	c.privacy.mu.Lock()
	c.privacy.st = PrivacyStatus{
		Answered: true,
		State:    st,
		CanBlock: flags&privacyFlagCanBlock != 0,
		Blocking: flags&privacyFlagBlocking != 0,
		Reason:   reason,
	}
	c.privacy.mu.Unlock()
	c.privacy.n.Add(1)
}

// PrivacyStatus returns the host's latest privacy screen state.
func (c *Client) PrivacyStatus() PrivacyStatus {
	c.privacy.mu.Lock()
	defer c.privacy.mu.Unlock()
	return c.privacy.st
}

// SetPrivacy asks the host to turn its privacy screen on (optionally
// blocking its local keyboard and mouse) or off.
func (c *Client) SetPrivacy(on, blockInput bool) {
	b := []byte{privacyVersion, 0, 0}
	if on {
		b[1] = 1
		if blockInput {
			b[2] = 1
		}
	}
	c.enqueueImportant(MsgPrivacyReq, b)
}
