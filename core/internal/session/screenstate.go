package session

import (
	"sync/atomic"
	"time"
)

// Host screen state (v1.19.1).
//
// A host whose desktop cannot be read (locked without the system service, the
// UAC secure desktop) or whose display is switched off used to send nothing at
// all, so a viewer that connected at that moment stayed on 「正在接收画面…」
// forever and one that was already watching had no idea why the picture froze.
// The host now reports why, and the viewer keeps the last picture and says so.
//
//	host -> viewer  MsgScreenState [state]   on every change (first one only
//	                                         when it is not ScreenNormal)
//
// Older viewers ignore the message; they still get the same text once as a
// MsgNotice in their log.

// MsgScreenState carries the host's ScreenState.
const MsgScreenState byte = 0x1C

// ScreenState says whether the host can currently show its desktop.
type ScreenState byte

const (
	// ScreenNormal: frames flow (or the desktop simply did not change).
	ScreenNormal ScreenState = 0
	// ScreenLocked: the lock screen / UAC secure desktop is up and this host
	// runs as a normal user process, which Windows does not allow to read it.
	// Only the system service (SYSTEM agent) can show it.
	ScreenLocked ScreenState = 1
	// ScreenDisplayOff: the console display is switched off (power saving or
	// the monitor was turned off). The host falls back to GDI or keeps the
	// last picture and tries to wake the display.
	ScreenDisplayOff ScreenState = 2
	// ScreenCaptureFailed: capture keeps failing for another reason.
	ScreenCaptureFailed ScreenState = 3
)

// ScreenStateProvider is implemented by screen sources that can tell why no
// picture is coming (platform.Capturer).
type ScreenStateProvider interface {
	ScreenState() ScreenState
}

// DisplayWaker is implemented by screen sources that can switch the console
// display back on (platform.Capturer).
type DisplayWaker interface {
	WakeDisplay()
}

// ScreenStateText is the long explanation shown on the viewer's picture area.
func ScreenStateText(st ScreenState) string {
	switch st {
	case ScreenLocked:
		return "对方已锁屏（或正在显示 UAC 安全桌面）：需要系统权限才能看到锁屏界面。请对方在「设置 → 系统服务 → 管理…」开启临时系统服务（点一次 UAC，退出即删除）或安装系统服务。解锁后画面自动恢复"
	case ScreenDisplayOff:
		return "对方显示器已关闭（息屏）：画面可能暂停在最后一帧，在画面上移动鼠标或按键即可唤醒"
	case ScreenCaptureFailed:
		return "对方暂时无法抓屏（可能正在切换用户或桌面），恢复后画面自动继续"
	}
	return ""
}

// ScreenStateShort is the short form for the status bar.
func ScreenStateShort(st ScreenState) string {
	switch st {
	case ScreenLocked:
		return "对方已锁屏（需对方开启临时系统服务或安装系统服务）"
	case ScreenDisplayOff:
		return "对方显示器已关闭"
	case ScreenCaptureFailed:
		return "对方暂时无法抓屏"
	}
	return ""
}

// screenStateTracker decides what the host reports. Capture failures only
// count as ScreenCaptureFailed after they lasted a while, so one failed tick
// during a desktop switch does not flash a message.
type screenStateTracker struct {
	sent      ScreenState
	checkedAt time.Time
	failSince time.Time
}

// screenFailGrace is how long capture must fail before the viewer is told.
const screenFailGrace = 1500 * time.Millisecond

// screenCheckEvery rate-limits the platform query (OpenInputDesktop etc.).
const screenCheckEvery = 500 * time.Millisecond

// next returns the state to report now and whether it changed. src is the
// platform's own view (ScreenNormal when the source cannot tell); failing
// says whether the latest capture failed.
func (t *screenStateTracker) next(now time.Time, src ScreenState, failing bool) (ScreenState, bool) {
	if failing {
		if t.failSince.IsZero() {
			t.failSince = now
		}
	} else {
		t.failSince = time.Time{}
	}
	st := src
	if st == ScreenNormal && !t.failSince.IsZero() && now.Sub(t.failSince) >= screenFailGrace {
		st = ScreenCaptureFailed
	}
	if st == t.sent {
		return st, false
	}
	t.sent = st
	return st, true
}

// due reports whether the platform should be asked again.
func (t *screenStateTracker) due(now time.Time) bool {
	if now.Sub(t.checkedAt) < screenCheckEvery {
		return false
	}
	t.checkedAt = now
	return true
}

// clientScreen is the viewer's copy of the host's state.
type clientScreen struct {
	state atomic.Int32
}

func (c *Client) handleScreenState(payload []byte) {
	if len(payload) < 1 {
		return
	}
	st := ScreenState(payload[0])
	// The host sends the same text as a MsgNotice (which older viewers log
	// too), so this only keeps the state for the window.
	c.screen.state.Store(int32(st))
}

// ScreenState returns the host's latest reported screen state.
func (c *Client) ScreenState() ScreenState {
	return ScreenState(c.screen.state.Load())
}

// FramesReceived counts the pictures (JPEG frames and video units) received.
func (c *Client) FramesReceived() uint64 { return c.frames.Load() }
