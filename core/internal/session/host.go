package session

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"mxpyrd/internal/audio"
)

// Cursor captures the remote cursor's position and shape without baking it
// into the desktop frame. The viewer renders the cursor locally so pointer
// movement does not force dirty-tile retransmits.
type Cursor struct {
	Visible bool
	NX      uint16 // normalized over the *captured* area (virtual or single monitor)
	NY      uint16
	Shape   CursorShape
}

// ScreenSource provides the captured desktop. maxWidth asks the source to
// shrink the picture (zero means native resolution); monitor selects one
// physical display (-1 means the whole virtual desktop).
type ScreenSource interface {
	Capture(maxWidth, monitor int) (*Image, error)
	// Cursor returns the current cursor state in normalized coordinates over
	// the same area Capture was last asked for. It must be cheap.
	Cursor() Cursor
	Size() (width, height int)
	Monitors() []Monitor
}

// DirtyRectProvider is an optional extension of ScreenSource. Backends that can
// report their own changed regions (DXGI Desktop Duplication does) implement it
// so the host can skip the CPU tile diff. native=false means the caller must
// diff by itself; a nil image with native=true means "no new frame this tick".
type DirtyRectProvider interface {
	CaptureDirty(maxWidth, monitor int) (*Image, []DirtyRect, bool, error)
}

// InputSink receives the viewer's mouse and keyboard events on the host side.
// Implementations are expected to be safe for use from a single goroutine.
type InputSink interface {
	MouseMove(nx, ny int)
	MouseButton(button int, down bool)
	MouseWheel(delta int)
	Key(vk, scan uint16, extended, down bool)
	ReleaseAll()
}

// HostOptions configures a Host.
type HostOptions struct {
	Password       string
	AllowControl   bool
	AllowClipboard bool
	Clipboard      Clipboard
	Logf           func(format string, args ...interface{})
	// OnSAS generates Ctrl+Alt+Del on the host. Nil when the host is not
	// running as the system service (the request is then refused).
	OnSAS func() error
	// InputBlocked, when set, is asked after a click or key press and
	// returns a non-empty explanation when Windows is dropping the injected
	// input (the foreground window runs with higher privileges). The viewer
	// then gets that explanation as a notice, at most every few seconds.
	InputBlocked func() string
	OnClient     func(remoteAddr string, connected bool)
	// OnViewer reports the desktop viewer with what it told about itself
	// (v1.18 viewers send their ID and computer name during approval;
	// otherwise the info is empty), for the host's connection panel.
	OnViewer func(v ViewerInfo, remoteAddr string, connected bool)

	// RequireApproval makes every connection wait for Approve (the host
	// user's accept / reject prompt); SetRequireApproval changes it later.
	RequireApproval bool
	Approve         func(req ApproveRequest) ApproveResult

	// Video, when set, lets the host stream H.264 / H.265 to viewers that
	// announce a matching decoder (MsgCodecCaps). Nil keeps JPEG only.
	Video VideoEncoderFactory
	// Codec restricts the video codecs the host offers: auto (default),
	// h264, h265 or jpeg, see ParseCodecPref.
	Codec string
	// NoUDP keeps video on the reliable stream even when the viewer offers
	// a UDP path.
	NoUDP bool

	// Audio, when set, lets viewers that ask hear this computer (v1.19).
	// AllowAudio is the 「允许传声音」 default for new connections,
	// MuteLocal mutes the local speakers while sound is sent.
	Audio      *audio.Backend
	AllowAudio bool
	MuteLocal  bool

	// Privacy, when set, lets a controlling viewer black out this
	// computer's monitors (v1.21, privacy.go). AllowPrivacy is the
	// 「允许对方开启隐私屏」 setting; OnPrivacy reports changes for the
	// host's window.
	Privacy      PrivacyScreen
	AllowPrivacy bool
	OnPrivacy    func(on, blockInput bool)

	// LockScreen, when set, lets a controlling viewer lock this computer
	// (v1.21, lock.go); LockOnDisconnect locks it when such a viewer
	// disconnects ([host] lock_on_disconnect).
	LockScreen       LockScreenFunc
	LockOnDisconnect bool

	// Mobile marks a phone host (FeatureMobile).
	Mobile bool
}

// Host accepts one viewer at a time over TCP, authenticates it and streams
// the local desktop to it.
type Host struct {
	src  ScreenSource
	sink InputSink
	opts HostOptions

	allow          atomic.Bool
	allowAudio     atomic.Bool
	allowPrivacy   atomic.Bool
	lockOnDisc     atomic.Bool
	muteLocal      atomic.Bool
	allowClipboard atomic.Bool
	requireApprove atomic.Bool
	clip           *clipboardSync

	mu   sync.Mutex
	ln   net.Listener
	sess *hostSession
	// files are the open file-transfer-only sessions (filexfer_host.go).
	files    map[*Conn]struct{}
	stopped  bool
	acceptWG sync.WaitGroup
	// lanUDP is the UDP socket on the listening port for LAN viewers.
	lanUDP *lanUDP
	// testUDPDrop, set by tests, drops outgoing video datagrams.
	testUDPDrop func() bool
}

// hookUDP lets tests adjust a host before it starts.
var hookUDP func(h *Host)

type hostSession struct {
	conn *Conn
	// Per-stage timings for MsgHostStats.
	capTimer, encTimer pipeTimer
	// blockedNoticeAt is the UnixNano of the last "input blocked" notice.
	blockedNoticeAt atomic.Int64
	fullEnc         encoder
	tileEnc         tileEncoder
	quality         atomic.Int32
	maxWidth        atomic.Int32
	jpegQuality     atomic.Int32
	fps             atomic.Int32
	maxKbps         atomic.Int32 // viewer's bitrate cap, 0 = automatic
	needFull        atomic.Bool
	viewOnly        atomic.Bool // the host's user switched this viewer to watch only
	monitor         atomic.Int32
	stop            chan struct{}
	once            sync.Once
	// ctrl carries small replies from the read loop (pong, notices) so the
	// read loop never waits behind a large video write.
	ctrl chan ctrlMsg
	// lastRead is the UnixNano of the last message from the viewer, for the
	// stall watchdog.
	lastRead atomic.Int64

	// Frame pacing, see MsgFrameAck.
	framesSent  atomic.Uint32
	framesAcked atomic.Uint32
	ackSeen     atomic.Bool
	ackCh       chan struct{}

	// Network adaptive quality, see qos.go.
	qos *qosController

	// Video codec negotiation, see host_video.go. codecWant holds the codec
	// chosen from the viewer's MsgCodecCaps (low byte) and the viewer's caps
	// (second byte); codecChanged tells the capture loop to pick it up.
	codecWant    atomic.Int32
	codecChanged atomic.Bool

	// Video over UDP, see host_udp.go.
	udpMu sync.Mutex
	udp   *hostUDP
	// Reference frame invalidation (MsgRFI): rfiPend is 1<<32 | the first
	// lost frame id while a request waits for the capture loop, 0 otherwise.
	rfiPend atomic.Uint64

	// Remote sound, see audio.go.
	audioMu       sync.Mutex
	sender        *audio.Sender
	audioSent     int // last AudioState sent, -1 none
	audioSentKbps int
	audioAsked    atomic.Bool // the viewer sent MsgAudioReq
	audioWant     atomic.Bool
	audioAllow    atomic.Bool
	audioKbps     atomic.Int32 // while capturing, taken from the video cap
	audioQ        chan []byte
	audioUDP      atomic.Uint64
	audioTCP      atomic.Uint64

	// Privacy screen, see privacy.go.
	priv privacyHost

	// Remote lock and display wake, see lock.go.
	couldControl atomic.Bool  // the viewer could control the host at some point
	kicked       atomic.Bool  // the local user ended the session
	featSent     atomic.Int32 // last MsgHostFeatures flags | 1<<8, 0 none
	displayOff   atomic.Bool  // the capture loop sees the display switched off
	wokeAt       atomic.Int64

	rectMu                                 sync.Mutex
	srcX, srcY, srcW, srcH                 int
	virtualX, virtualY, virtualW, virtualH int
}

type ctrlMsg struct {
	typ     byte
	payload []byte
}

// sendCtrl queues a small message without blocking the read loop.
func (s *hostSession) sendCtrl(typ byte, payload []byte) {
	select {
	case s.ctrl <- ctrlMsg{typ, payload}:
	default:
	}
}

func (s *hostSession) ctrlLoop() {
	// The viewer pings every 2 seconds; 8 seconds of silence means either
	// the network or this side's reader is stuck. Record where every
	// goroutine is, once, for diagnosis.
	watch := time.NewTicker(2 * time.Second)
	defer watch.Stop()
	s.lastRead.Store(time.Now().UnixNano())
	dumped := false
	for {
		select {
		case <-s.stop:
			return
		case <-watch.C:
			if !dumped && time.Since(time.Unix(0, s.lastRead.Load())) > 8*time.Second {
				dumped = true
				dumpStacks("被控端 8 秒没有收到控制端数据")
			}
		case m := <-s.ctrl:
			if err := s.conn.WriteMsg(m.typ, m.payload); err != nil {
				return
			}
		}
	}
}

func (s *hostSession) setCaptureRect(x, y, w, h int) {
	s.rectMu.Lock()
	s.srcX, s.srcY, s.srcW, s.srcH = x, y, w, h
	s.rectMu.Unlock()
}

func (s *hostSession) captureRect() (x, y, w, h int) {
	s.rectMu.Lock()
	defer s.rectMu.Unlock()
	return s.srcX, s.srcY, s.srcW, s.srcH
}

func (s *hostSession) setVirtualRect(x, y, w, h int) {
	s.rectMu.Lock()
	s.virtualX, s.virtualY, s.virtualW, s.virtualH = x, y, w, h
	s.rectMu.Unlock()
}

func (s *hostSession) virtualRect() (x, y, w, h int) {
	s.rectMu.Lock()
	defer s.rectMu.Unlock()
	return s.virtualX, s.virtualY, s.virtualW, s.virtualH
}

func (s *hostSession) closeStop() {
	s.once.Do(func() { close(s.stop) })
}

// NewHost creates a host. src and sink must not be nil.
func NewHost(src ScreenSource, sink InputSink, opts HostOptions) *Host {
	h := &Host{src: src, sink: sink, opts: opts}
	h.allow.Store(opts.AllowControl)
	h.allowAudio.Store(opts.AllowAudio)
	h.allowPrivacy.Store(opts.AllowPrivacy)
	h.lockOnDisc.Store(opts.LockOnDisconnect)
	h.muteLocal.Store(opts.MuteLocal)
	h.requireApprove.Store(opts.RequireApproval)
	h.allowClipboard.Store(opts.AllowClipboard)
	if opts.Clipboard != nil {
		h.clip = &clipboardSync{clip: opts.Clipboard}
		h.clip.onErr = func(err error) { h.logf("写入本机剪贴板失败: %v", err) }
		h.clip.send = h.sendClipboard
	}
	return h
}

// SetAllowClipboard toggles text clipboard synchronisation at runtime.
func (h *Host) SetAllowClipboard(v bool) {
	h.allowClipboard.Store(v)
}

func (h *Host) sendClipboard(text string) {
	h.mu.Lock()
	sess := h.sess
	h.mu.Unlock()
	if sess == nil {
		return
	}
	_ = sess.conn.WriteMsg(MsgClipboard, []byte(text))
}

func (h *Host) hasSession() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sess != nil
}

func (h *Host) clipboardLoop() {
	ticker := time.NewTicker(clipboardPollInterval)
	defer ticker.Stop()
	for range ticker.C {
		if h.isStopped() {
			return
		}
		if !h.allowClipboard.Load() || !h.hasSession() {
			continue
		}
		h.clip.poll()
	}
}

// SetAllowControl toggles remote input at runtime. When disabled the viewer
// keeps receiving frames but its mouse and keyboard events are ignored.
// SetPassword changes the access password for new connections; a viewer
// already connected stays connected.
func (h *Host) SetPassword(p string) {
	h.mu.Lock()
	h.opts.Password = p
	h.mu.Unlock()
}

func (h *Host) password() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.opts.Password
}

// SetRequireApproval turns the accept prompt for new connections on or off.
func (h *Host) SetRequireApproval(v bool) { h.requireApprove.Store(v) }

// SetViewOnly makes the current desktop viewer watch only (true) or lets it
// control again, as far as AllowControl allows; the viewer gets a notice.
func (h *Host) SetViewOnly(v bool) {
	h.mu.Lock()
	hs := h.sess
	h.mu.Unlock()
	if hs == nil || hs.viewOnly.Swap(v) == v {
		return
	}
	if v {
		h.logf("本机用户切换为只看不控：对方的键鼠操作不再生效")
		hs.sendCtrl(MsgNotice, []byte("对方已切换为「只看不控」，暂时不能操作"))
	} else {
		h.logf("本机用户恢复了对方的控制")
		hs.sendCtrl(MsgNotice, []byte("对方已恢复你的控制"))
	}
	h.refreshPolicy()
}

// ViewOnly reports whether the current viewer is watch-only.
func (h *Host) ViewOnly() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sess != nil && h.sess.viewOnly.Load()
}

// Kick disconnects the current desktop viewer.
func (h *Host) Kick() {
	h.mu.Lock()
	hs := h.sess
	h.mu.Unlock()
	if hs != nil {
		hs.kicked.Store(true)
		h.logf("本机用户断开了当前连接")
		_ = hs.conn.WriteMsg(MsgNotice, []byte("对方断开了连接"))
		hs.closeStop()
		_ = hs.conn.Close()
	}
}

// canControl reports whether input from hs is applied.
func (h *Host) canControl(hs *hostSession) bool {
	return h.allow.Load() && !hs.viewOnly.Load()
}

func (h *Host) SetAllowControl(v bool) {
	h.allow.Store(v)
	h.refreshPolicy()
}

// AllowControl reports the current remote input policy.
func (h *Host) AllowControl() bool {
	return h.allow.Load()
}

func (h *Host) logf(format string, args ...interface{}) {
	if h.opts.Logf != nil {
		h.opts.Logf(format, args...)
	}
}

// Start opens the listening socket and starts accepting viewers.
func (h *Host) Start(addr string) error {
	if h.opts.Password == "" {
		return errors.New("访问密码不能为空")
	}

	h.mu.Lock()
	if h.stopped {
		h.mu.Unlock()
		return errors.New("服务已停止")
	}
	if h.ln != nil {
		h.mu.Unlock()
		return errors.New("服务已经在运行")
	}
	if hookUDP != nil {
		hookUDP(h)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		h.mu.Unlock()
		return fmt.Errorf("监听 %s 失败: %w", addr, err)
	}
	h.mu.Unlock()
	return h.Serve(ln)
}

// Serve accepts viewers from an existing listener, such as the public P2P /
// relay listener from the transport package. The host owns ln afterwards and
// closes it on Stop.
func (h *Host) Serve(ln net.Listener) error {
	if h.opts.Password == "" {
		_ = ln.Close()
		return errors.New("访问密码不能为空")
	}
	h.mu.Lock()
	if h.stopped || h.ln != nil {
		running := h.ln != nil
		h.mu.Unlock()
		_ = ln.Close()
		if running {
			return errors.New("服务已经在运行")
		}
		return errors.New("服务已停止")
	}
	h.ln = ln
	if !h.opts.NoUDP && h.lanUDP == nil {
		if l := openLanUDP(ln); l != nil {
			h.lanUDP = l
			go h.lanUDPLoop(l)
		}
	}
	h.mu.Unlock()

	h.acceptWG.Add(1)
	go h.acceptLoop(ln)
	if h.clip != nil {
		go h.clipboardLoop()
	}
	return nil
}

// Addr returns the address the host listens on, e.g. "192.168.1.7:9527".
func (h *Host) Addr() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ln == nil {
		return ""
	}
	return h.ln.Addr().String()
}

// Stop closes the listener and terminates the active session.
func (h *Host) Stop() {
	h.mu.Lock()
	h.stopped = true
	ln := h.ln
	h.ln = nil
	sess := h.sess
	lu := h.lanUDP
	h.lanUDP = nil
	var files []*Conn
	for c := range h.files {
		files = append(files, c)
	}
	h.mu.Unlock()
	for _, c := range files {
		_ = c.Close()
	}

	if ln != nil {
		_ = ln.Close()
	}
	if lu != nil {
		_ = lu.c.Close()
	}
	if sess != nil {
		sess.closeStop()
		_ = sess.conn.Close()
	}
}

func (h *Host) acceptLoop(ln net.Listener) {
	defer h.acceptWG.Done()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if h.isStopped() {
				return
			}
			h.logf("接受连接失败: %v", err)
			time.Sleep(200 * time.Millisecond)
			continue
		}
		go h.handle(conn)
	}
}

func (h *Host) isStopped() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.stopped
}

func (h *Host) isBusy() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sess != nil
}

func (h *Host) handle(conn net.Conn) {
	defer func() {
		if r := recover(); r != nil {
			h.logf("会话处理发生内部错误: %v\n%s", r, debug.Stack())
		}
	}()

	remote := conn.RemoteAddr().String()
	h.logf("收到来自 %s 的连接请求", remote)

	busyFn := func(files bool) bool {
		if files {
			return h.fileCount() >= maxFileSessions
		}
		return h.isBusy()
	}
	var approve approveFunc
	var viewer ViewerInfo
	// audioChoice is the prompt's 「允许声音」 answer: 0 none, 1 yes, 2 no.
	var audioChoice atomic.Int32
	if h.requireApprove.Load() && h.opts.Approve != nil {
		ask := h.runApprove(remote, &audioChoice)
		approve = func(files bool, info ViewerInfo, gone <-chan struct{}) ApproveResult {
			viewer = info
			h.logf("等待本机用户接受来自 %s 的连接…", describeViewer(info, remote))
			r := ask(files, info, gone)
			switch r {
			case ApproveAccept:
				h.logf("本机用户接受了 %s 的连接", describeViewer(info, remote))
			case ApproveReject:
				h.logf("本机用户拒绝了 %s 的连接", describeViewer(info, remote))
			default:
				h.logf("%d 秒内无人接受 %s 的连接，已自动拒绝", int(ApproveTimeout.Seconds()), describeViewer(info, remote))
			}
			return r
		}
	}
	sc, files, err := serverHandshake(conn, h.password(), busyFn, approve)
	if err != nil {
		_ = conn.Close()
		switch {
		case errors.Is(err, ErrBadPassword):
			h.logf("%s 密码错误，已拒绝", remote)
		case errors.Is(err, ErrBusy) && files:
			h.logf("%s 文件传输被拒绝：同时进行的文件传输已达 %d 个", remote, maxFileSessions)
		case errors.Is(err, ErrBusy):
			h.logf("%s 连接被拒绝：已有其他连接", remote)
		case errors.Is(err, ErrRejected), errors.Is(err, ErrApproveTimeout):
		case errors.Is(err, errViewerGone):
			h.logf("%s 在等待接受时取消了连接", remote)
		case errors.Is(err, ErrProtocol):
			h.logf("%s 使用了不兼容的协议或错误的客户端（若开启了「连接需本机接受」，对方需 v1.18 以上）", remote)
		default:
			h.logf("与 %s 握手失败: %v", remote, err)
		}
		return
	}
	if files {
		h.serveFiles(sc, remote)
		return
	}

	h.mu.Lock()
	if h.sess != nil {
		h.mu.Unlock()
		_ = sc.Close()
		return
	}
	hs := &hostSession{conn: sc, stop: make(chan struct{}), ackCh: make(chan struct{}, 1), qos: newQoS(), ctrl: make(chan ctrlMsg, 64),
		audioQ: make(chan []byte, 16), audioSent: -1}
	switch audioChoice.Load() {
	case 1:
		hs.audioAllow.Store(true)
	case 2:
		hs.audioAllow.Store(false)
	default:
		hs.audioAllow.Store(h.allowAudio.Load())
	}
	hs.quality.Store(1)
	preset := PresetSettings(1)
	hs.maxWidth.Store(int32(preset.MaxWidth))
	hs.jpegQuality.Store(int32(preset.Quality))
	hs.fps.Store(int32(preset.FPS))
	hs.monitor.Store(-1)
	vw, vh := h.src.Size()
	monitors := h.src.Monitors()
	vx, vy, vw, vh := virtualBounds(monitors, vw, vh)
	hs.setVirtualRect(vx, vy, vw, vh)
	hs.setCaptureRect(vx, vy, vw, vh)
	h.sess = hs
	h.mu.Unlock()

	for i, m := range monitors {
		primary := ""
		if m.Primary {
			primary = "（主屏）"
		}
		h.logf("显示器 %d：%dx%d @ %d,%d%s", i+1, m.Width, m.Height, m.X, m.Y, primary)
	}
	h.logf("虚拟桌面：%dx%d @ %d,%d", vw, vh, vx, vy)

	defer func() {
		hs.closeStop()
		hs.stopAudio()
		h.endPrivacy(hs)
		h.lockAfterSession(hs)
		_ = sc.Close()
		h.sink.ReleaseAll()
		h.mu.Lock()
		if h.sess == hs {
			h.sess = nil
		}
		h.mu.Unlock()
		h.logf("与 %s 的连接已断开", remote)
		if h.opts.OnClient != nil {
			h.opts.OnClient(remote, false)
		}
		if h.opts.OnViewer != nil {
			h.opts.OnViewer(viewer, remote, false)
		}
	}()

	if h.opts.OnClient != nil {
		h.opts.OnClient(remote, true)
	}
	if h.opts.OnViewer != nil {
		h.opts.OnViewer(viewer, remote, true)
	}
	if h.allow.Load() {
		h.logf("客户端 %s 已登录，允许远程操作", remote)
	} else {
		h.logf("客户端 %s 已登录，仅观看模式", remote)
	}

	w, hgt := h.src.Size()
	info := ScreenInfo{Width: w, Height: hgt, Monitors: monitors}
	if err := sc.WriteMsg(MsgScreenInfo, encodeScreenInfo(info)); err != nil {
		return
	}
	if h.opts.Privacy != nil {
		// The capability: v1.21 viewers show the 「隐私屏」 button.
		h.sendPrivacyState(hs)
	}
	h.sendFeatures(hs)

	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		h.readLoop(hs)
	}()
	go hs.qosLoop()
	go hs.ctrlLoop()
	go hs.audioLoop()

	h.captureLoop(hs)

	// Closing the socket unblocks the reader.
	_ = sc.Close()
	<-readDone
}

func (h *Host) applyMouse(hs *hostSession, m MouseEvent) {
	switch m.Kind {
	case MouseMove:
		h.moveMouse(hs, int(m.NX), int(m.NY))
	case MouseDown:
		h.moveMouse(hs, int(m.NX), int(m.NY))
		h.sink.MouseButton(int(m.Button), true)
		h.checkInputBlocked(hs)
	case MouseUp:
		h.moveMouse(hs, int(m.NX), int(m.NY))
		h.sink.MouseButton(int(m.Button), false)
	case MouseWheel:
		h.sink.MouseWheel(int(m.Delta))
	}
}

// checkInputBlocked tells the viewer, at most every 5 seconds, when the
// host's input injection is being dropped by Windows.
func (h *Host) checkInputBlocked(hs *hostSession) {
	if h.opts.InputBlocked == nil {
		return
	}
	now := time.Now().UnixNano()
	if now-hs.blockedNoticeAt.Load() < int64(5*time.Second) {
		return
	}
	msg := h.opts.InputBlocked()
	if msg == "" {
		return
	}
	hs.blockedNoticeAt.Store(now)
	h.logf("%s", msg)
	hs.sendCtrl(MsgNotice, []byte(msg))
}

// moveMouse converts coordinates relative to the captured area (possibly a
// single monitor) into the 0..65535 range over the whole virtual desktop that
// SendInput expects.
func (h *Host) moveMouse(hs *hostSession, nx, ny int) {
	cx, cy, cw, ch := hs.captureRect()
	vx, vy, vw, vh := hs.virtualRect()
	if cw > 1 && ch > 1 && vw > 1 && vh > 1 {
		px := cx + nx*cw/65535
		py := cy + ny*ch/65535
		nx = (px - vx) * 65535 / (vw - 1)
		ny = (py - vy) * 65535 / (vh - 1)
	}
	if nx < 0 {
		nx = 0
	} else if nx > 65535 {
		nx = 65535
	}
	if ny < 0 {
		ny = 0
	} else if ny > 65535 {
		ny = 65535
	}
	h.sink.MouseMove(nx, ny)
}

func (h *Host) readLoop(hs *hostSession) {
	defer hs.closeStop()
	defer func() {
		if r := recover(); r != nil {
			h.logf("读取客户端消息时发生内部错误: %v\n%s", r, debug.Stack())
		}
	}()

	for {
		typ, payload, err := hs.conn.ReadMsg()
		hs.lastRead.Store(time.Now().UnixNano())
		if err != nil {
			if isUnexpectedClose(err) {
				h.logf("读取客户端数据失败: %v", err)
			}
			return
		}

		switch typ {
		case MsgMouse:
			if !h.canControl(hs) {
				continue
			}
			m, err := decodeMouse(payload)
			if err != nil {
				continue
			}
			h.wakeOnInput(hs)
			h.applyMouse(hs, m)
		case MsgKey:
			if !h.canControl(hs) {
				continue
			}
			k, err := decodeKey(payload)
			if err != nil {
				continue
			}
			h.wakeOnInput(hs)
			h.sink.Key(k.VK, k.Scan, k.Extended, k.Down)
			if k.Down {
				h.checkInputBlocked(hs)
			}
		case MsgPing:
			hs.sendCtrl(MsgPong, payload)
		case MsgQuality:
			if len(payload) >= 1 {
				level := int(payload[0])
				if level < 0 || level > 2 {
					level = 1
				}
				preset := PresetSettings(level)
				hs.maxWidth.Store(int32(preset.MaxWidth))
				hs.jpegQuality.Store(int32(preset.Quality))
				hs.fps.Store(int32(preset.FPS))
				hs.quality.Store(int32(level))
				hs.qos.resetRatio()
				// The next update has to be a keyframe: the capture size and
				// the JPEG quality may both have changed.
				hs.needFull.Store(true)
				h.logf("控制端切换画质：%s", qualityName(level))
			}
		case MsgStreamSettings:
			s, err := decodeStreamSettings(payload)
			if err != nil {
				continue
			}
			oldWidth := int(hs.maxWidth.Load())
			oldQuality := int(hs.jpegQuality.Load())
			hs.maxWidth.Store(int32(s.MaxWidth))
			hs.jpegQuality.Store(int32(s.Quality))
			hs.fps.Store(int32(s.FPS))
			oldKbps := int(hs.maxKbps.Load())
			hs.maxKbps.Store(int32(s.MaxKbps))
			hs.qos.resetRatio()
			if oldWidth != s.MaxWidth || oldQuality != s.Quality {
				hs.needFull.Store(true)
			}
			capText := "自动"
			if s.MaxKbps > 0 {
				capText = fmt.Sprintf("%d kbps", s.MaxKbps)
			}
			if oldKbps != s.MaxKbps {
				h.logf("控制端设置码率上限：%s", capText)
			}
			h.logf("控制端设置：宽度 %d，JPEG 质量 %d，目标帧率 %d，码率上限 %s", s.MaxWidth, s.Quality, s.FPS, capText)
		case MsgRequestKey:
			hs.needFull.Store(true)
		case MsgClipboard:
			if h.allowClipboard.Load() && h.clip != nil {
				h.clip.apply(string(payload))
			}
		case MsgSelectMonitor:
			if len(payload) >= 1 {
				idx := int(int8(payload[0]))
				count := len(h.src.Monitors())
				if idx >= count {
					idx = -1
				}
				hs.monitor.Store(int32(idx))
				hs.needFull.Store(true)
				if idx < 0 {
					h.logf("控制端切换屏幕：全部（共 %d 块）", count)
				} else {
					h.logf("控制端切换屏幕：第 %d 块（共 %d 块）", idx+1, count)
				}
			}
		case MsgDisconnect:
			return
		case MsgSAS:
			if !h.canControl(hs) {
				continue
			}
			if h.opts.OnSAS == nil {
				hs.sendCtrl(MsgNotice, []byte("对方未以系统服务（或临时系统服务）方式运行，无法发送 Ctrl+Alt+Del"))
				continue
			}
			if err := h.opts.OnSAS(); err != nil {
				h.logf("发送 Ctrl+Alt+Del 失败: %v", err)
				hs.sendCtrl(MsgNotice, []byte("发送 Ctrl+Alt+Del 失败: "+err.Error()))
			} else {
				h.logf("控制端发送了 Ctrl+Alt+Del")
			}
		case MsgFrameAck:
			if len(payload) >= 4 {
				hs.onFrameAck(binary.BigEndian.Uint32(payload))
			}
		case MsgUDPOffer:
			h.handleUDPOffer(hs, payload)
		case MsgAudioReq:
			h.handleAudioReq(hs, payload)
		case MsgPrivacyReq:
			h.handlePrivacyReq(hs, payload)
		case MsgLockScreen:
			h.handleLockReq(hs, payload)
		case MsgRFI:
			if first, _, ok := decodeRFI(payload); ok {
				hs.queueRFI(first)
			}
		case MsgUDPReady:
			if u := hs.udpState(); u != nil {
				u.ready()
			}
		case MsgUDPStats:
			if u := hs.udpState(); u != nil {
				if s, ok := decodeUDPStats(payload); ok {
					u.onStats(s)
				}
			}
		case MsgCodecCaps:
			caps, pref, err := decodeCodecCaps(payload)
			if err != nil {
				continue
			}
			codec := h.negotiateCodec(caps, pref)
			hs.codecWant.Store(int32(codec) | int32(caps)<<8)
			hs.codecChanged.Store(true)
			hs.needFull.Store(true)
		}
	}
}

// maxFramesInFlight bounds how many frames may be on the wire unacknowledged
// once the viewer acknowledges frames. Two keeps the pipe busy on a LAN while
// capping the delay on a slow path to roughly two frames' transfer time.
const maxFramesInFlight = 2

// ackWaitLimit stops a lost acknowledgement from freezing the stream.
const ackWaitLimit = 2 * time.Second

func (hs *hostSession) onFrameAck(n uint32) {
	for {
		cur := hs.framesAcked.Load()
		if int32(n-cur) <= 0 || hs.framesAcked.CompareAndSwap(cur, n) {
			break
		}
	}
	hs.qos.onAck(n)
	hs.ackSeen.Store(true)
	select {
	case hs.ackCh <- struct{}{}:
	default:
	}
}

// waitForWindow blocks until fewer than maxFramesInFlight frames are
// unacknowledged. It returns false when the session stops.
func (hs *hostSession) waitForWindow() bool {
	if !hs.ackSeen.Load() {
		return true
	}
	deadline := time.NewTimer(ackWaitLimit)
	defer deadline.Stop()
	for int32(hs.framesSent.Load()-hs.framesAcked.Load()) >= maxFramesInFlight {
		select {
		case <-hs.stop:
			return false
		case <-hs.ackCh:
		case <-deadline.C:
			return true
		}
	}
	return true
}

// writeFrame sends one MsgFrame and counts it for pacing.
func (hs *hostSession) writeFrame(payload []byte) error {
	hs.qos.onSend(hs.framesSent.Add(1))
	return hs.conn.WriteMsg(MsgFrame, payload)
}

// qosLoop feeds the adaptive quality controller once a second.
func (hs *hostSession) qosLoop() {
	ticker := time.NewTicker(qosSampleEvery)
	defer ticker.Stop()
	for {
		select {
		case <-hs.stop:
			return
		case now := <-ticker.C:
			hs.qos.tick(now)
		}
	}
}

func (h *Host) captureLoop(hs *hostSession) {
	defer func() {
		if r := recover(); r != nil {
			h.logf("抓屏循环发生内部错误: %v\n%s", r, debug.Stack())
		}
	}()

	var d differ
	vs := &hostVideo{h: h, hs: hs}
	defer vs.close()
	forceFull := true
	idleFrames := 0
	lastMonitor, lastFrameW, lastFrameH := -2, -1, -1
	lastCurNX, lastCurNY, lastCurShape := uint16(0), uint16(0), CursorHidden
	lastNative, nativeLogged := false, false
	lastQoSW, lastQoSQ, lastQoSFPS := -1, -1, -1
	lastStats := time.Now()

	pause := func(dur time.Duration) bool {
		if dur <= 0 {
			return true
		}
		select {
		case <-hs.stop:
			return false
		case <-time.After(dur):
			return true
		}
	}

	var capFail captureFailLog
	var scr screenStateTracker
	srcState := ScreenNormal
	// reportScreen tells the viewer why no picture comes (locked without the
	// service, display off, capture failing) and when it is back. The display
	// is never woken from here: v1.19.1 woke it every 30 seconds while any
	// viewer was connected, which kept turning a sleeping monitor back on.
	// It is woken only when the viewer sends input (wakeOnInput).
	reportScreen := func(failing bool) {
		now := time.Now()
		if sp, ok := h.src.(ScreenStateProvider); ok && scr.due(now) {
			srcState = sp.ScreenState()
		}
		st, changed := scr.next(now, srcState, failing)
		hs.displayOff.Store(st == ScreenDisplayOff)
		if !changed {
			return
		}
		hs.sendCtrl(MsgScreenState, []byte{byte(st)})
		if st == ScreenNormal {
			h.logf("画面状态：已恢复")
			hs.sendCtrl(MsgNotice, []byte("对方画面已恢复"))
			// The viewer may hold a stale picture: start over with a whole
			// frame / keyframe.
			hs.needFull.Store(true)
			return
		}
		h.logf("画面状态：%s", ScreenStateShort(st))
		hs.sendCtrl(MsgNotice, []byte(ScreenStateText(st)))
	}
	for {
		select {
		case <-hs.stop:
			return
		default:
		}
		// Wait for the viewer to catch up before capturing, so the frame
		// that goes out next is current rather than queued behind others.
		if !hs.waitForWindow() {
			return
		}

		monitor := int(hs.monitor.Load())
		vx, vy, vw, vh := hs.virtualRect()
		sx, sy, sw, sh := captureSourceRect(h.src.Monitors(), monitor, vx, vy, vw, vh)

		if hs.codecChanged.Swap(false) {
			want := hs.codecWant.Load()
			vs.switchTo(byte(want), uint8(want>>8))
			forceFull = true
		}
		level := int(hs.quality.Load())

		// The viewer's settings are the ceiling; the adaptive controller
		// shrinks frames and slows the rate when the path cannot carry them.
		var maxWidth, quality, fps int
		ratio := qosRatioMax
		if vs.active() {
			// Video: QoS drives the bitrate; the width only shrinks as a
			// last resort.
			maxWidth, ratio, fps = hs.qos.videoEffective(
				int(hs.maxWidth.Load()), int(hs.fps.Load()), sw, level)
			if vs.widthCap > 0 && (maxWidth == 0 || maxWidth > vs.widthCap) {
				maxWidth = vs.widthCap
			}
		} else {
			maxWidth, quality, fps = hs.qos.effective(
				int(hs.maxWidth.Load()), int(hs.jpegQuality.Load()), int(hs.fps.Load()),
				sw, level)
		}
		if fps < 1 {
			fps = 1
		}
		if !vs.active() && (maxWidth != lastQoSW || quality != lastQoSQ || absInt(fps-lastQoSFPS) >= 3) {
			if on, base, excess, ratio := hs.qos.status(); on && lastQoSW >= 0 {
				w := "原生"
				if maxWidth > 0 {
					w = fmt.Sprintf("%d", maxWidth)
				}
				h.logf("网络自适应：宽度 %s，JPEG 质量 %d，帧率 %d（基线 %d ms，排队 %d ms，比例 %.2f）",
					w, quality, fps, base, excess, ratio)
			}
			// A sharper setting after a cut: refresh the regions that were
			// sent at the lower quality.
			if lastQoSQ >= 0 && quality >= lastQoSQ+10 && maxWidth == lastQoSW {
				hs.needFull.Store(true)
			}
			lastQoSW, lastQoSQ, lastQoSFPS = maxWidth, quality, fps
		}
		if now := time.Now(); now.Sub(lastStats) >= time.Second {
			h.sendStats(hs, vs, statsInput{
				nativeW: sw, nativeH: sh, sentW: lastFrameW, sentH: lastFrameH,
				level: level, maxWidth: maxWidth, quality: quality, fps: fps,
				ratio: ratio, native: lastNative, elapsed: now.Sub(lastStats),
			})
			lastStats = now
		}
		interval := time.Second / time.Duration(fps)
		start := time.Now()
		vs.tickStart = start

		if hs.needFull.Swap(false) {
			forceFull = true
		}

		// The cursor travels on its own channel: moving the pointer no longer
		// changes a single desktop pixel, so it cannot create dirty tiles.
		if cur := h.src.Cursor(); cur.NX != lastCurNX || cur.NY != lastCurNY || cur.Shape != lastCurShape {
			_ = hs.conn.WriteMsg(MsgCursor, encodeCursor(CursorEvent{NX: cur.NX, NY: cur.NY, Shape: cur.Shape}))
			lastCurNX, lastCurNY, lastCurShape = cur.NX, cur.NY, cur.Shape
		}

		// Prefer the backend's own dirty rectangles (DXGI Desktop Duplication)
		// so whole frames never have to be diffed on the CPU. Sources without
		// that support report native=false and the CPU differ takes over.
		var img *Image
		var nativeDirty []DirtyRect
		native := false
		var err error
		capStart := time.Now()
		if ds, ok := h.src.(DirtyRectProvider); ok {
			img, nativeDirty, native, err = ds.CaptureDirty(maxWidth, monitor)
		} else {
			img, err = h.src.Capture(maxWidth, monitor)
		}
		if err == nil && img != nil {
			hs.capTimer.add(time.Since(capStart))
		}
		if err == nil {
			capFail.ok(h.logf)
		}
		reportScreen(err != nil)
		if err != nil {
			select {
			case <-hs.stop:
				return
			default:
			}
			capFail.fail(err, h.logf)
			if !pause(500 * time.Millisecond) {
				return
			}
			continue
		}
		if img == nil || img.Width <= 0 || img.Height <= 0 {
			if !native {
				if !pause(200 * time.Millisecond) {
					return
				}
				continue
			}
			// The backend had no new desktop frame during this tick. Polling is
			// cheap for a native backend, and a short interval keeps the first
			// click or keystroke after an idle period responsive.
			idleFrames++
			if vs.active() {
				keyDone, ok, err := vs.idle(forceFull, level, ratio, fps)
				if err != nil {
					h.logf("发送视频帧失败: %v", err)
					return
				}
				if !ok {
					forceFull = true
				} else if keyDone {
					forceFull = false
				}
			}
			dur := interval - time.Since(start)
			if idleFrames > 5 {
				dur = 80 * time.Millisecond
			}
			if !pause(dur) {
				return
			}
			continue
		}

		hs.setCaptureRect(sx, sy, sw, sh)
		h.privacyCheckFrame(hs, img, sx, sy, sw, sh)

		frameWidth, frameHeight := img.Width, img.Height
		if monitor != lastMonitor || frameWidth != lastFrameW || frameHeight != lastFrameH {
			if monitor < 0 {
				h.logf("当前画面：全部屏幕，尺寸 %dx%d", frameWidth, frameHeight)
			} else {
				h.logf("当前画面：屏幕 %d，尺寸 %dx%d", monitor+1, frameWidth, frameHeight)
			}
			lastMonitor, lastFrameW, lastFrameH = monitor, frameWidth, frameHeight
		}

		if !nativeLogged || native != lastNative {
			if native {
				h.logf("脏矩形来源：DXGI 原生")
			} else {
				h.logf("脏矩形来源：GDI CPU 比对")
			}
			lastNative, nativeLogged = native, true
		}

		if vs.active() {
			// Video mode: encode the whole frame whenever anything changed.
			changed := forceFull
			if native {
				changed = changed || len(nativeDirty) > 0
			} else if d.sizeChanged(img) || len(d.changedTiles(img)) > 0 {
				changed = true
			}
			var ok bool
			var err error
			if changed {
				if !native {
					d.commitAll(img)
				}
				ok, err = vs.changed(img, forceFull, level, ratio, fps)
				idleFrames = 0
			} else {
				idleFrames++
				_, ok, err = vs.idle(false, level, ratio, fps)
			}
			if err != nil {
				h.logf("发送视频帧失败: %v", err)
				return
			}
			if !ok {
				// Video was abandoned: the JPEG path takes over with a full frame.
				d.reset()
				forceFull = true
				continue
			}
			if changed {
				forceFull = false
			}
			dur := interval - time.Since(start)
			if idleFrames > 5 {
				dur = 250 * time.Millisecond
				if native {
					dur = 80 * time.Millisecond
				}
			}
			if !pause(dur) {
				return
			}
			continue
		}

		full := forceFull || d.sizeChanged(img)
		if !full && native {
			// A dirty region that covers most of the screen is cheaper to send
			// as one complete JPEG.
			area := 0
			for _, dr := range nativeDirty {
				area += dr.W * dr.H
			}
			if area*100 >= frameWidth*frameHeight*60 {
				full = true
			}
		}

		if full {
			encStart := time.Now()
			jpeg, err := hs.fullEnc.encode(img, quality)
			hs.encTimer.add(time.Since(encStart))
			if err != nil {
				h.logf("整帧编码失败: %v", err)
				if !pause(200 * time.Millisecond) {
					return
				}
				continue
			}
			if err := hs.writeFrame(encodeFullFrame(frameWidth, frameHeight, jpeg)); err != nil {
				h.logf("发送整帧失败: %v", err)
				return
			}
			d.commitAll(img)
			forceFull = false
			idleFrames = 0
		} else {
			var rects []tileRect
			if native {
				rects = dirtyToTiles(nativeDirty, frameWidth, frameHeight)
			} else {
				rects = d.changedTiles(img)
			}

			if len(rects) == 0 {
				idleFrames++
			} else {
				// Merge neighbouring dirty tiles into fewer, larger packets.
				rects = aggregateRects(rects, frameWidth, frameHeight)
				encStart := time.Now()
				tiles, sent := hs.encodeTiles(img, rects, quality)
				hs.encTimer.add(time.Since(encStart))
				if len(tiles) > 0 {
					if err := hs.writeFrame(encodeTileFrame(frameWidth, frameHeight, tiles)); err != nil {
						h.logf("发送瓦片失败: %v", err)
						return
					}
				}
				d.commit(img, sent)
				idleFrames = 0
			}
		}

		dur := interval - time.Since(start)
		if idleFrames > 5 {
			// The desktop is static; poll slowly instead of burning CPU.
			dur = 250 * time.Millisecond
		}
		if !pause(dur) {
			return
		}
	}
}

// tileEncodeWorkers caps how many tiles are encoded at the same time. JPEG
// encoding is the dominant cost when a click changes a large area and dozens of
// tiles are produced; doing it serially made the viewer fill the picture in one
// block at a time while it waited for the next tile.
const tileEncodeWorkers = 8

// encodeTiles encodes every changed rectangle and returns the tiles together
// with the rectangles that were actually encoded, keeping the original order.
func (hs *hostSession) encodeTiles(img *Image, rects []tileRect, quality int) ([]Tile, []tileRect) {
	if len(rects) == 0 {
		return nil, nil
	}

	workers := runtime.GOMAXPROCS(0)
	if workers > tileEncodeWorkers {
		workers = tileEncodeWorkers
	}
	if workers > len(rects) {
		workers = len(rects)
	}

	if workers <= 1 {
		tiles := make([]Tile, 0, len(rects))
		sent := make([]tileRect, 0, len(rects))
		for _, r := range rects {
			data, err := hs.tileEnc.encode(img, r, quality)
			if err != nil {
				continue
			}
			// The encoder reuses its buffer, so keep a copy.
			tiles = append(tiles, Tile{X: r.X, Y: r.Y, W: r.W, H: r.H, JPEG: append([]byte(nil), data...)})
			sent = append(sent, r)
		}
		return tiles, sent
	}

	type slot struct {
		tile Tile
		rect tileRect
		ok   bool
	}
	slots := make([]slot, len(rects))
	index := make(chan int, len(rects))
	for i := range rects {
		index <- i
	}
	close(index)

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// A tileEncoder reuses its scratch buffers, so every worker needs
			// its own instance.
			enc := &tileEncoder{}
			for i := range index {
				r := rects[i]
				data, err := enc.encode(img, r, quality)
				if err != nil {
					continue
				}
				slots[i] = slot{
					tile: Tile{X: r.X, Y: r.Y, W: r.W, H: r.H, JPEG: append([]byte(nil), data...)},
					rect: r,
					ok:   true,
				}
			}
		}()
	}
	wg.Wait()

	tiles := make([]Tile, 0, len(rects))
	sent := make([]tileRect, 0, len(rects))
	for _, s := range slots {
		if !s.ok {
			continue
		}
		tiles = append(tiles, s.tile)
		sent = append(sent, s.rect)
	}
	return tiles, sent
}

// negotiateCodec picks the codec for a viewer's MsgCodecCaps and logs it.
func (h *Host) negotiateCodec(viewerCaps uint8, viewerPref byte) byte {
	var hostCaps uint8
	hostMask, hostPref := ParseCodecPref(h.opts.Codec)
	if h.opts.Video != nil {
		hostCaps = h.opts.Video.EncoderCaps() & hostMask
	}
	codec := chooseCodec(viewerCaps, viewerPref, hostCaps, hostPref)
	if viewerCaps == 0 {
		h.logf("控制端要求使用 JPEG 画面")
	} else {
		h.logf("视频编码协商：控制端可解码 %s，本机可编码 %s，选用 %s",
			CodecCapsString(viewerCaps), CodecCapsString(hostCaps), CodecName(codec))
	}
	return codec
}

func qualityName(level int) string {
	switch level {
	case 0:
		return "流畅"
	case 2:
		return "清晰"
	default:
		return "均衡"
	}
}

func virtualBounds(monitors []Monitor, defW, defH int) (x, y, w, h int) {
	if len(monitors) == 0 {
		return 0, 0, defW, defH
	}
	minX, minY := monitors[0].X, monitors[0].Y
	maxX := monitors[0].X + monitors[0].Width
	maxY := monitors[0].Y + monitors[0].Height
	for _, m := range monitors[1:] {
		if m.X < minX {
			minX = m.X
		}
		if m.Y < minY {
			minY = m.Y
		}
		if m.X+m.Width > maxX {
			maxX = m.X + m.Width
		}
		if m.Y+m.Height > maxY {
			maxY = m.Y + m.Height
		}
	}
	return minX, minY, maxX - minX, maxY - minY
}

func captureSourceRect(monitors []Monitor, index, vx, vy, vw, vh int) (x, y, w, h int) {
	if index >= 0 && index < len(monitors) {
		m := monitors[index]
		return m.X, m.Y, m.Width, m.Height
	}
	return vx, vy, vw, vh
}

func isUnexpectedClose(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, ErrClosed) {
		return false
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return false
	}
	return true
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
