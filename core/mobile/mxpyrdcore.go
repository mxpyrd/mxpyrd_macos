// Package mxpyrdcore is the gomobile-facing API of the mxpy_rd viewer: the app
// (Flutter + a small Kotlin / Swift plugin) calls it to connect to a Windows
// host and to send input, and gets the compressed video back through
// Listener. Decoding happens natively (MediaCodec / VideoToolbox), so Go never
// touches pixels.
//
// Build (on macOS): gomobile bind -target=macos ./mobile
//
//	(see scripts/build-macos.sh)
package mxpyrdcore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"mxpyrd/internal/hostnet"
	"mxpyrd/internal/session"
	"mxpyrd/internal/transport"
)

// Version of the macOS viewer core (mxpyrd_macos).
const Version = "0.2.0"

// DefaultLANPort is the desktop host's default listen port.
const DefaultLANPort = "9527"

// Session states passed to Listener.OnState.
const (
	StateConnecting = 1
	StateWaitAccept = 2 // password ok, host user must click accept
	StateConnected  = 3
	StateClosed     = 4
)

// Codecs passed to Listener.OnVideoFormat.
const (
	CodecH264 = 1
	CodecH265 = 2
)

// Listener receives everything the session reports. Methods are called from
// Go goroutines; the native side must hop to its own thread.
type Listener interface {
	OnState(state int, message string)
	// OnScreen reports the remote virtual desktop size and monitor count.
	OnScreen(width, height, monitors int)
	// OnVideoFormat is called before the first access unit of a new stream
	// (and again whenever codec or size changes): recreate the decoder.
	OnVideoFormat(codec, width, height int)
	// OnVideo delivers one Annex-B access unit.
	OnVideo(data []byte, key bool)
	// OnCursor is the remote pointer position (0..65535) and shape.
	OnCursor(nx, ny, shape int)
	OnClipboard(text string)
	OnLog(message string)
}

// Options configure Connect. Zero values are fine for a LAN connection.
type Options struct {
	// Mode: "auto" (P2P first, then relay), "p2p", "relay". Only used when
	// the peer is an ID.
	Mode   string
	Server string // public server, host:port or tls://host:port
	Token  string // must match the host's [network] token
	// ServerKey is the server's access key (mxpy_rd_server [server]
	// access_key, desktop [network] server_key), empty when it has none.
	ServerKey string
	STUN      string // extra STUN servers, comma separated
	// PunchTimeout is how many seconds P2P punching may take before
	// falling back to the relay (3-60, 0 = default 12), like the desktop
	// [network] p2p_timeout.
	PunchTimeout int
	// Codec: auto, h264, h265.
	Codec string
	// H265 tells whether the device has a working HEVC decoder.
	H265 bool
	// NoUDP keeps video on the reliable stream.
	NoUDP bool
	// MaxKbps caps the bitrate (0 = automatic). MaxWidth limits the
	// stream width (0 = full).
	MaxKbps  int
	MaxWidth int
	FPS      int
	// DeviceName is shown to the host user ("iPhone of ...").
	DeviceName string
	// Audio asks for the host's sound from the start (needs SetAudioOutput
	// and a build with libopus).
	Audio bool
}

// NewOptions returns options with sensible defaults.
func NewOptions() *Options {
	return &Options{Mode: "auto", Codec: "auto", FPS: 30}
}

// Session is one connection to a host.
type Session struct {
	l          Listener
	mu         sync.Mutex
	client     *session.Client
	cancel     context.CancelFunc
	closed     atomic.Bool
	path       string
	jpegWarned atomic.Bool
	audioOut   AudioOutput
	audioWant  bool
}

// NewSession creates an idle session.
func NewSession(l Listener) *Session {
	return &Session{l: l}
}

// ParsePeerKind returns "lan" for an IP / host name, "id" for an ID, or an
// error text for invalid input.
func ParsePeerKind(peer string) (string, error) {
	p, err := hostnet.ParsePeer(peer, DefaultLANPort)
	if err != nil {
		return "", err
	}
	if p.LAN {
		return "lan", nil
	}
	return "id", nil
}

// FormatID groups a 9-digit ID as "123 456 789".
func FormatID(id string) string { return hostnet.FormatID(id) }

// ParseShareText extracts peer and password from a pasted share block;
// returns "" for peer when there is none. Result is "peer\npassword".
func ParseShareText(text string) string {
	p, pwd, ok := hostnet.ParseShareText(text)
	if !ok {
		return ""
	}
	return p + "\n" + pwd
}

// Connect dials asynchronously; progress and errors arrive via OnState.
func (s *Session) Connect(peer, password string, opts *Options) {
	if opts == nil {
		opts = NewOptions()
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	s.cancel = cancel
	s.audioWant = opts.Audio
	s.mu.Unlock()
	go s.run(ctx, peer, password, *opts)
}

func (s *Session) logf(format string, args ...interface{}) {
	s.l.OnLog(fmt.Sprintf(format, args...))
}

func (s *Session) run(ctx context.Context, peerText, password string, o Options) {
	s.l.OnState(StateConnecting, "正在连接…")
	p, err := hostnet.ParsePeer(peerText, DefaultLANPort)
	if err != nil {
		s.finish(err)
		return
	}
	if p.LAN {
		s.logf("正在连接 %s（局域网直连）", p.Addr)
	} else {
		s.logf("正在连接 ID %s（%s，服务器 %s）", hostnet.FormatID(p.ID), o.Mode, o.Server)
	}
	s.logf("本机解码能力：H.264%s；UDP 画面：%s；码率上限：%s", map[bool]string{true: " / H.265", false: ""}[o.H265],
		map[bool]string{true: "关", false: "开"}[o.NoUDP], kbpsText(o.MaxKbps))
	opts := session.ClientOptions{
		Viewer: session.ViewerInfo{Name: o.DeviceName},
		OnWaitApproval: func() {
			s.l.OnState(StateWaitAccept, "密码正确，等待对方点击接受（最多 30 秒）…")
		},
		OnFrame: func(b *session.Bitmap, dirty []session.DirtyRect) {
			// Video frames come through the forwarding decoder; a frame
			// with dirty rects is the JPEG tile stream.
			if dirty != nil && s.jpegWarned.CompareAndSwap(false, true) {
				s.l.OnState(StateConnected, "对方使用 JPEG 画面，手机端暂不支持，请在被控端设置里把画面编码改为自动")
			}
		},
		OnScreenInfo: func(info session.ScreenInfo) {
			s.l.OnScreen(info.Width, info.Height, len(info.Monitors))
		},
		OnCursor: func(c session.CursorEvent) {
			s.l.OnCursor(int(c.NX), int(c.NY), int(c.Shape))
		},
		OnClose:          func(err error) { s.finish(err) },
		Logf:             s.logf,
		Clipboard:        &mobileClipboard{l: s.l},
		ClipboardEnabled: true,
		Video:            &forwardFactory{s: s, h265: o.H265},
		Codec:            o.Codec,
		NoUDP:            o.NoUDP,
	}
	if b := s.audioBackend(); b != nil {
		opts.Audio = b
		opts.AudioEnabled = o.Audio
	}

	var client *session.Client
	if p.LAN {
		s.path = "局域网直连"
		client, err = session.Dial(p.Addr, password, opts)
	} else {
		mode, perr := transport.ParseMode(o.Mode)
		if perr != nil || !mode.Public() {
			mode = transport.ModeAuto
		}
		if strings.TrimSpace(o.Server) == "" {
			s.finish(errors.New("连接 ID 需要先在设置里填写服务器地址"))
			return
		}
		cfg := transport.Config{Mode: mode, Server: strings.TrimSpace(o.Server), Room: p.ID, Token: strings.TrimSpace(o.Token), AccessKey: strings.TrimSpace(o.ServerKey)}
		for _, x := range strings.FieldsFunc(o.STUN, func(r rune) bool { return r == ',' || r == ';' || r == ' ' }) {
			cfg.STUN = append(cfg.STUN, x)
		}
		if o.PunchTimeout > 0 {
			cfg.P2PTimeout = time.Duration(o.PunchTimeout) * time.Second
		}
		// Show "trying P2P (up to N s)" / "falling back to relay" on the connecting screen.
		cfg.OnStage = func(t string) { s.l.OnState(StateConnecting, t) }
		if verr := cfg.Validate(); verr != nil {
			s.finish(verr)
			return
		}
		conn, derr := transport.Dial(ctx, cfg, transport.Logf(s.logf))
		if derr != nil {
			s.finish(derr)
			return
		}
		if conn.Path() == "p2p" || strings.HasPrefix(conn.Path(), "p2p") {
			s.path = "P2P 直连"
		} else {
			s.path = "服务器中转"
		}
		client, err = session.DialConn(conn, password, opts)
	}
	if err != nil {
		s.finish(err)
		return
	}
	if ctx.Err() != nil || s.closed.Load() {
		client.Close()
		return
	}
	s.mu.Lock()
	s.client = client
	want := s.audioWant
	s.mu.Unlock()
	client.Start()
	// The tab may have been muted (sent to the back) while dialing.
	if opts.Audio != nil && want != o.Audio {
		client.SetAudioEnabled(want)
	}
	if o.MaxKbps > 0 || o.MaxWidth > 0 || o.FPS > 0 {
		// Mac 屏幕大、网络多为局域网：默认「清晰」档（原分辨率、质量 95），
		// 手机端沿用的「均衡」档（质量 80）在 Mac 上发糊。
		st := session.PresetSettings(2)
		if o.MaxWidth > 0 {
			st.MaxWidth = o.MaxWidth
		}
		if o.FPS > 0 {
			st.FPS = o.FPS
		}
		st.MaxKbps = o.MaxKbps
		client.SendStreamSettings(st)
	}
	s.l.OnState(StateConnected, "已连接（"+s.path+"）")
}

func kbpsText(k int) string {
	if k <= 0 {
		return "自动"
	}
	return fmt.Sprintf("%d kbps", k)
}

func (s *Session) finish(err error) {
	if s.closed.Swap(true) {
		return
	}
	msg := "已断开"
	if err != nil {
		msg = err.Error()
		s.logf("连接结束：%s", msg)
	} else {
		s.logf("已主动断开")
	}
	s.l.OnState(StateClosed, msg)
}

func (s *Session) c() *session.Client {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.client
}

// Close ends the session (also cancels a dial in progress).
func (s *Session) Close() {
	s.mu.Lock()
	cancel, c := s.cancel, s.client
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if c != nil {
		c.Close()
	}
	s.finish(nil)
}

// Path is "局域网直连", "P2P 直连" or "服务器中转" once connected.
func (s *Session) Path() string { return s.path }

// StatsText is a one-line status for the toolbar.
func (s *Session) StatsText() string {
	c := s.c()
	if c == nil {
		return ""
	}
	st := c.Stats()
	t := fmt.Sprintf("%dx%d %.0f fps %.0f KB/s %d ms", st.Width, st.Height, st.FPS, st.KBps, st.RTT.Milliseconds())
	if st.UDP {
		t += " UDP"
	}
	return t + " · " + s.path
}

// StatusJSON is everything the status bar shows, as JSON: this side's
// receive figures plus the host's latest pipeline report ("host", present
// only when the host sent one in the last 5 s). Call it instead of
// StatsText, not beside it: each call starts a new 1 s sample.
func (s *Session) StatusJSON() string {
	c := s.c()
	if c == nil {
		return ""
	}
	st := c.Stats()
	out := map[string]interface{}{
		"path":     s.path,
		"w":        st.Width,
		"h":        st.Height,
		"fps":      st.FPS,
		"kbs":      st.KBps,
		"rtt":      st.RTT.Milliseconds(),
		"udp":      st.UDP,
		"repaired": st.UDPRepaired,
		"lost":     st.UDPLost,
	}
	if st.HasHost {
		out["host"] = st.Host
	}
	b, _ := json.Marshal(out)
	return string(b)
}

// --- input ----------------------------------------------------------------

// MouseMove moves the remote pointer; nx, ny in 0..65535.
func (s *Session) MouseMove(nx, ny int) {
	if c := s.c(); c != nil {
		c.SendMouseMove(nx, ny)
	}
}

// MouseButton: button 0 left, 1 right, 2 middle.
func (s *Session) MouseButton(button int, down bool, nx, ny int) {
	if c := s.c(); c != nil {
		c.SendMouseButton(button, down, nx, ny)
	}
}

// Click is down + up at one position.
func (s *Session) Click(button, nx, ny int) {
	if c := s.c(); c != nil {
		c.SendMouseMove(nx, ny)
		c.SendMouseButton(button, true, nx, ny)
		c.SendMouseButton(button, false, nx, ny)
	}
}

// Wheel scrolls; delta is a multiple of 120, positive = up.
func (s *Session) Wheel(delta int) {
	if c := s.c(); c != nil {
		c.SendWheel(delta)
	}
}

// Key sends one Windows virtual-key transition.
func (s *Session) Key(vk int, down bool) {
	if c := s.c(); c != nil {
		c.SendKey(session.KeyEvent{Down: down, VK: uint16(vk), Extended: extendedVK(vk)})
	}
}

// Combo presses the keys in order and releases them in reverse, e.g.
// "17,18,46" for Ctrl+Alt+Del (sent as SAS instead, see SendSAS).
func (s *Session) Combo(vks string) {
	var keys []int
	for _, f := range strings.Split(vks, ",") {
		var v int
		if _, err := fmt.Sscanf(strings.TrimSpace(f), "%d", &v); err == nil && v > 0 && v < 256 {
			keys = append(keys, v)
		}
	}
	for _, k := range keys {
		s.Key(k, true)
	}
	for i := len(keys) - 1; i >= 0; i-- {
		s.Key(keys[i], false)
	}
}

// TypeText types text on the host. ASCII goes as key events; anything else
// is pasted through the host clipboard (Ctrl+V).
func (s *Session) TypeText(text string) {
	c := s.c()
	if c == nil || text == "" {
		return
	}
	ascii := true
	for _, r := range text {
		if r >= 0x80 || (r < 0x20 && r != '\n' && r != '\t') {
			ascii = false
			break
		}
	}
	if !ascii || utf8.RuneCountInString(text) > 64 {
		c.SendClipboardText(text)
		// Let the host apply the clipboard before pasting.
		time.Sleep(150 * time.Millisecond)
		s.Combo("17,86")
		return
	}
	for _, r := range text {
		vk, shift := asciiVK(r)
		if vk == 0 {
			continue
		}
		if shift {
			s.Key(vkShift, true)
		}
		s.Key(vk, true)
		s.Key(vk, false)
		if shift {
			s.Key(vkShift, false)
		}
	}
}

// SendClipboard puts text on the host clipboard.
func (s *Session) SendClipboard(text string) {
	if c := s.c(); c != nil {
		c.SendClipboardText(text)
	}
}

// SendSAS asks for Ctrl+Alt+Del (works when the host runs as a service).
func (s *Session) SendSAS() {
	if c := s.c(); c != nil {
		c.SendSAS()
	}
}

// LockScreen locks the host (v1.21+ hosts).
func (s *Session) LockScreen() {
	if c := s.c(); c != nil {
		c.LockScreen()
	}
}

// SelectMonitor streams one monitor, -1 = all.
func (s *Session) SelectMonitor(index int) {
	if c := s.c(); c != nil {
		c.SendMonitor(index)
	}
}

// SetQuality: 0 fluent, 1 balanced, 2 sharp.
func (s *Session) SetQuality(level int) {
	if c := s.c(); c != nil {
		c.SendQuality(level)
	}
}

// SetMaxKbps caps the bitrate (0 = automatic) keeping the current preset.
func (s *Session) SetStream(maxWidth, fps, maxKbps int) {
	if c := s.c(); c != nil {
		st := session.PresetSettings(1)
		if maxWidth > 0 {
			st.MaxWidth = maxWidth
		}
		if fps > 0 {
			st.FPS = fps
		}
		st.MaxKbps = maxKbps
		c.SendStreamSettings(st)
	}
}

// RequestKey asks for a keyframe (call after a native decoder error or
// when the surface was recreated).
func (s *Session) RequestKey() {
	if c := s.c(); c != nil {
		c.RequestKey()
	}
}

// --- video forwarding -----------------------------------------------------

type forwardFactory struct {
	s    *Session
	h265 bool
}

func (f *forwardFactory) DecoderCaps() uint8 {
	caps := session.CodecCapH264
	if f.h265 {
		caps |= session.CodecCapH265
	}
	return caps
}

func (f *forwardFactory) NewDecoder(codec byte, width, height int) (session.VideoDecoder, error) {
	c := CodecH264
	switch codec {
	case session.CodecH264:
	case session.CodecH265:
		c = CodecH265
	default:
		return nil, fmt.Errorf("不支持的编码 %d", codec)
	}
	f.s.l.OnVideoFormat(c, width, height)
	return &forwardDecoder{s: f.s, codec: c}, nil
}

type forwardDecoder struct {
	s     *Session
	codec int
}

// Decode hands the access unit to the native decoder. It reports a picture
// so the session keeps its frame counters; the bitmap is never filled.
func (d *forwardDecoder) Decode(data []byte, _ *session.Bitmap) (bool, error) {
	d.s.l.OnVideo(data, isKeyAU(data, d.codec))
	return true, nil
}

func (d *forwardDecoder) Name() string {
	if d.codec == CodecH265 {
		return "系统 HEVC 解码"
	}
	return "系统 H.264 解码"
}
func (d *forwardDecoder) Hardware() bool { return true }
func (d *forwardDecoder) Close()         {}

// isKeyAU looks for an IDR / IRAP NAL unit.
func isKeyAU(b []byte, codec int) bool {
	for i := 0; i+3 < len(b); i++ {
		if b[i] == 0 && b[i+1] == 0 && b[i+2] == 1 {
			h := b[i+3]
			if codec == CodecH265 {
				t := (h >> 1) & 0x3f
				if t >= 16 && t <= 21 {
					return true
				}
			} else if h&0x1f == 5 {
				return true
			}
			i += 2
		}
	}
	return false
}

// --- clipboard ------------------------------------------------------------

// mobileClipboard never reports local text by itself (the app pushes it with
// SendClipboard); text from the host goes to the listener.
type mobileClipboard struct{ l Listener }

func (m *mobileClipboard) Text() (string, error)  { return "", nil }
func (m *mobileClipboard) SetText(t string) error { m.l.OnClipboard(t); return nil }
