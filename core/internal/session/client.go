package session

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"mxpyrd/internal/audio"
)

// ClientOptions configures a viewer connection. All callbacks are invoked
// from background goroutines; the UI is responsible for marshalling them onto
// its own thread.
type ClientOptions struct {
	// Viewer identifies this side when the host asks its user to accept the
	// connection (v1.18); OnWaitApproval runs while it waits for that.
	Viewer         ViewerInfo
	OnWaitApproval func()

	OnFrame          func(b *Bitmap, dirty []DirtyRect)
	OnScreenInfo     func(info ScreenInfo)
	OnCursor         func(c CursorEvent)
	OnClose          func(err error)
	Logf             func(format string, args ...interface{})
	Clipboard        Clipboard
	ClipboardEnabled bool

	// Video, when set, lets the viewer receive H.264 / H.265 from hosts
	// that support it; it announces its decoders with MsgCodecCaps. Nil keeps
	// the JPEG stream.
	Video VideoDecoderFactory
	// Codec selects the video codec: auto (default), h264, h265 or jpeg,
	// see ParseCodecPref.
	Codec string
	// NoUDP keeps video on the reliable stream (no MsgUDPOffer).
	NoUDP bool

	// Audio, when set, lets the viewer play the host's sound (v1.19);
	// AudioEnabled is whether to ask for it from the start.
	Audio        *audio.Backend
	AudioEnabled bool
}

type outMsg struct {
	typ     byte
	payload []byte
}

// Client is the controlling side of a session.
type Client struct {
	conn        *Conn
	opts        ClientOptions
	fullDec     decoder
	tileDec     decoder
	frame       *Bitmap
	clip        *clipboardSync
	clipEnabled atomic.Bool

	out chan outMsg
	// hi carries input and control messages from the UI thread and the
	// keyboard hook; it is sent before out and never blocks the caller.
	hi      chan outMsg
	hiDrops atomic.Int64
	// framesSeen counts MsgFrame and MsgVideo messages; only readLoop
	// touches it.
	framesSeen uint32

	// Video decoding state, only touched by readLoop (see client_video.go).
	vdec      VideoDecoder
	vdecCodec byte
	waitKey   bool
	decErrs   int
	videoOff  bool

	// Video over UDP (client_udp.go). videoMu serialises the decoder
	// between the stream reader and the UDP decode loop; udpLive is set by
	// the first UDP frame (stream video is ignored from then on), udpOff by
	// MsgUDPOff.
	videoMu    sync.Mutex
	udpMu      sync.Mutex
	udp        *clientUDP
	udpLive    bool
	udpOff     bool
	lastKeyReq time.Time

	// Reference frame invalidation (client_udp.go), under videoMu. udpRFI is
	// set when the host accepts MsgRFI; rfiWait while a loss waits for the
	// host's recovery frame (frames are decoded but not shown meanwhile).
	udpRFI      atomic.Bool
	lastUDPID   uint32
	udpIDSeen   bool
	rfiWait     bool
	rfiSince    time.Time // newest request
	rfiStart    time.Time // first request of this wait
	rfiOK       int       // recoveries without a keyframe
	rfiTimeouts int
	rfiLogAt    time.Time

	// Remote sound (audio.go).
	audioOn       atomic.Bool
	audioAnswered atomic.Bool
	audioState    atomic.Int32
	audioKbps     atomic.Int32
	localAudioDev atomic.Bool
	audioViaUDP   atomic.Bool
	audioLast     atomic.Int64
	audioMu       sync.Mutex
	player        *audio.Player
	playerPtr     atomic.Pointer[audio.Player]

	// Host screen state (screenstate.go).
	screen clientScreen
	// Host privacy screen (privacy.go).
	privacy clientPrivacy
	// Host feature flags (lock.go).
	features clientFeatures

	done     chan struct{}
	closeOne sync.Once
	closed   atomic.Bool

	lastRecv atomic.Int64
	frames   atomic.Uint64
	bytes    atomic.Uint64
	rttMs    atomic.Int64

	statsMu      sync.Mutex
	sampleTime   time.Time
	sampleFrames uint64
	sampleBytes  uint64
	fps          float64
	kbps         float64
	width        int
	height       int

	// Host pipeline report (MsgHostStats) and this side's decode cost.
	hostStats   HostStats
	hostStatsAt time.Time
	decTimer    pipeTimer
	decMs       float64
	decName     string
	decHW       bool
}

// Stats is a snapshot of the viewer's throughput.
type Stats struct {
	FPS    float64
	KBps   float64
	RTT    time.Duration
	Width  int
	Height int

	// Host is the host's latest pipeline report; HasHost is false for hosts
	// older than v1.12.1 or before the first report.
	Host    HostStats
	HasHost bool
	// DecodeMs is this side's average video decode time per frame, Decoder
	// the decoder in use (empty for JPEG).
	DecodeMs  float64
	Decoder   string
	DecoderHW bool
	// UDP is true while video arrives as datagrams; UDPRepaired and
	// UDPLost count frames that needed parity and frames given up.
	UDP         bool
	UDPRepaired uint32
	UDPLost     uint32
}

// Dial connects to a host and performs the password handshake.
func Dial(addr, password string, opts ClientOptions) (*Client, error) {
	dialer := net.Dialer{Timeout: 8 * time.Second}
	raw, err := dialer.Dial("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("无法连接 %s: %w", addr, err)
	}

	return DialConn(raw, password, opts)
}

// DialConn performs the password handshake over an already connected stream
// (for example a P2P or relayed connection) and returns the viewer. The
// client owns raw afterwards.
func DialConn(raw net.Conn, password string, opts ClientOptions) (*Client, error) {
	sc, err := clientHandshake(raw, password, protocolMagic, &opts.Viewer, opts.OnWaitApproval)
	if err != nil {
		_ = raw.Close()
		return nil, err
	}

	c := &Client{
		conn: sc,
		opts: opts,
		out:  make(chan outMsg, 512),
		hi:   make(chan outMsg, 1024),
		done: make(chan struct{}),
	}
	c.lastRecv.Store(time.Now().UnixNano())
	c.clipEnabled.Store(opts.ClipboardEnabled)
	c.audioOn.Store(opts.AudioEnabled)
	c.features.flags.Store(-1)
	if opts.Clipboard != nil {
		c.clip = &clipboardSync{clip: opts.Clipboard}
		c.clip.onErr = func(err error) { c.logf("写入本机剪贴板失败: %v", err) }
		c.clip.send = func(text string) {
			c.enqueueImportant(MsgClipboard, []byte(text))
		}
	}
	return c, nil
}

// Start launches the receive, send and keepalive loops.
func (c *Client) Start() {
	go c.sendLoop()
	c.announceCodecs()
	c.offerUDP()
	c.requestAudio()
	go c.readLoop()
	go c.pingLoop()
	if c.clip != nil {
		go c.clipboardLoop()
	}
}

// SetClipboardEnabled turns local clipboard synchronisation on or off.
func (c *Client) SetClipboardEnabled(v bool) {
	c.clipEnabled.Store(v)
}

func (c *Client) clipboardLoop() {
	ticker := time.NewTicker(clipboardPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-ticker.C:
			if c.clipEnabled.Load() {
				c.clip.poll()
			}
		}
	}
}

func (c *Client) logf(format string, args ...interface{}) {
	if c.opts.Logf != nil {
		c.opts.Logf(format, args...)
	}
}

func (c *Client) readLoop() {
	defer func() {
		if r := recover(); r != nil {
			c.logf("客户端读取循环发生内部错误: %v", r)
			c.fail(fmt.Errorf("内部错误: %v", r))
		}
	}()
	defer func() {
		c.stopPlayer()
		c.closeUDP()
		c.videoMu.Lock()
		c.closeVideo()
		c.videoMu.Unlock()
	}()

	for {
		typ, payload, err := c.conn.ReadMsg()
		if err != nil {
			c.fail(err)
			return
		}
		c.lastRecv.Store(time.Now().UnixNano())

		switch typ {
		case MsgFrame:
			c.handleFrame(payload)
			// Acknowledge after painting so the host paces itself to what
			// this side can actually display (see MsgFrameAck).
			c.videoMu.Lock()
			c.ackFrame()
			c.videoMu.Unlock()
		case MsgVideo:
			c.videoMu.Lock()
			if !c.udpLive {
				c.handleVideo(payload)
				// Same counter as MsgFrame: pacing and QoS do not care
				// which codec carried the picture.
				c.ackFrame()
			}
			c.videoMu.Unlock()
		case MsgUDPAccept:
			go c.handleUDPAccept(payload)
		case MsgUDPSent:
			c.handleUDPSent(payload)
		case MsgUDPOff:
			c.handleUDPOff(payload)
		case MsgCodecInfo:
			c.handleCodecInfo(payload)
		case MsgAudioState:
			c.handleAudioState(payload)
		case MsgScreenState:
			c.handleScreenState(payload)
		case MsgPrivacyState:
			c.handlePrivacyState(payload)
		case MsgHostFeatures:
			c.handleHostFeatures(payload)
		case MsgAudio:
			c.pushAudio(payload, false)
		case MsgHostStats:
			if s, err := decodeHostStats(payload); err == nil {
				c.statsMu.Lock()
				c.hostStats, c.hostStatsAt = s, time.Now()
				c.statsMu.Unlock()
			}
		case MsgScreenInfo:
			info, err := decodeScreenInfo(payload)
			if err != nil {
				continue
			}
			c.statsMu.Lock()
			c.width, c.height = info.Width, info.Height
			c.statsMu.Unlock()
			if c.opts.OnScreenInfo != nil {
				c.opts.OnScreenInfo(info)
			}
		case MsgPong:
			if len(payload) >= 8 {
				sent := int64(binary.BigEndian.Uint64(payload))
				if rtt := time.Now().UnixMilli() - sent; rtt >= 0 && rtt < 60000 {
					c.rttMs.Store(rtt)
				}
			}
		case MsgNotice:
			if len(payload) > 0 {
				c.logf("%s", string(payload))
			}
		case MsgClipboard:
			if c.clipEnabled.Load() && c.clip != nil {
				c.clip.apply(string(payload))
			}
		case MsgCursor:
			ce, err := decodeCursor(payload)
			if err != nil {
				continue
			}
			if c.opts.OnCursor != nil {
				c.opts.OnCursor(ce)
			}
		}
	}
}

func (c *Client) ackFrame() {
	c.framesSeen++
	var ack [4]byte
	binary.BigEndian.PutUint32(ack[:], c.framesSeen)
	c.enqueueImportant(MsgFrameAck, ack[:])
}

func (c *Client) sendLoop() {
	for {
		// Input first: a key press must not wait behind queued acks.
		select {
		case m := <-c.hi:
			if err := c.conn.WriteMsg(m.typ, m.payload); err != nil {
				c.fail(err)
				return
			}
			continue
		default:
		}
		select {
		case <-c.done:
			return
		case m := <-c.hi:
			if err := c.conn.WriteMsg(m.typ, m.payload); err != nil {
				c.fail(err)
				return
			}
		case m := <-c.out:
			if err := c.conn.WriteMsg(m.typ, m.payload); err != nil {
				c.fail(err)
				return
			}
		}
	}
}

func (c *Client) handleFrame(payload []byte) {
	f, err := decodeFrame(payload)
	if err != nil {
		return
	}
	bmp, dirty, err := c.applyFrame(f)
	if err != nil {
		if !errors.Is(err, errNeedKey) {
			c.logf("画面解码失败: %v", err)
		}
		c.requestKey()
		return
	}
	c.frames.Add(1)
	c.bytes.Add(uint64(len(payload)))
	if c.opts.OnFrame != nil {
		c.opts.OnFrame(bmp, dirty)
	}
}

func (c *Client) pingLoop() {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-ticker.C:
			if time.Since(time.Unix(0, c.lastRecv.Load())) > 12*time.Second {
				dumpStacks("控制端 12 秒没有收到被控端数据")
				c.fail(ErrTimeout)
				return
			}
			var buf [8]byte
			binary.BigEndian.PutUint64(buf[:], uint64(time.Now().UnixMilli()))
			c.enqueue(MsgPing, buf[:])
		}
	}
}

// enqueue adds a message to the send queue without blocking. Mouse moves may
// be dropped under extreme congestion, which is preferable to freezing the UI.
func (c *Client) enqueue(typ byte, payload []byte) {
	if c.closed.Load() {
		return
	}
	select {
	case c.out <- outMsg{typ: typ, payload: payload}:
	default:
	}
}

// enqueueInput queues a message from the UI thread or the keyboard hook.
// It never blocks: a stalled connection must not freeze the window (and a
// blocked low-level hook would freeze the whole desktop's keyboard).
func (c *Client) enqueueInput(typ byte, payload []byte) {
	if c.closed.Load() {
		return
	}
	select {
	case c.hi <- outMsg{typ: typ, payload: payload}:
	default:
		if c.hiDrops.Add(1) == 1 {
			c.logf("网络发送阻塞，部分键鼠操作被丢弃")
		}
	}
}

// enqueueImportant blocks for a short while so key events are not lost.
// Only the network goroutines use it; UI code goes through enqueueInput.
func (c *Client) enqueueImportant(typ byte, payload []byte) {
	if c.closed.Load() {
		return
	}
	select {
	case c.out <- outMsg{typ: typ, payload: payload}:
	case <-c.done:
	case <-time.After(2 * time.Second):
	}
}

func (c *Client) fail(err error) {
	c.closeOne.Do(func() {
		c.closed.Store(true)
		norm := normalizeErr(err)
		last := time.Unix(0, c.lastRecv.Load())
		since := time.Since(last)
		if c.lastRecv.Load() == 0 {
			since = 0
		}
		c.logf("会话异常结束: %v（最后收到数据 %s 前，累计 %d 帧 / %d 字节）",
			norm, since.Round(time.Millisecond), c.frames.Load(), c.bytes.Load())
		_ = c.conn.Close()
		close(c.done)
		if c.opts.OnClose != nil {
			c.opts.OnClose(norm)
		}
	})
}

// Close terminates the session. It does not invoke OnClose, because a close
// initiated by the user is not an error.
func (c *Client) Close() {
	c.closeOne.Do(func() {
		c.closed.Store(true)
		close(c.done)
		c.stopPlayer()
		// Say goodbye without ever blocking the caller (the UI thread): a
		// stalled link would otherwise hold it until the write deadline.
		go func() {
			sent := make(chan struct{})
			go func() {
				_ = c.conn.WriteMsg(MsgDisconnect, nil)
				close(sent)
			}()
			select {
			case <-sent:
			case <-time.After(time.Second):
			}
			_ = c.conn.Close()
		}()
	})
}

func (c *Client) isDone() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// Done is closed once the connection is gone.
func (c *Client) Done() <-chan struct{} {
	return c.done
}

// SendMouseMove forwards a normalized pointer position.
func (c *Client) SendMouseMove(nx, ny int) {
	c.enqueue(MsgMouse, encodeMouse(MouseEvent{Kind: MouseMove, NX: clampU16(nx), NY: clampU16(ny)}))
}

// SendMouseButton forwards a button transition at a normalized position.
func (c *Client) SendMouseButton(button int, down bool, nx, ny int) {
	kind := MouseUp
	if down {
		kind = MouseDown
	}
	c.enqueueInput(MsgMouse, encodeMouse(MouseEvent{
		Kind:   kind,
		Button: byte(button),
		NX:     clampU16(nx),
		NY:     clampU16(ny),
	}))
}

// SendWheel forwards a wheel event; delta is a multiple of 120.
func (c *Client) SendWheel(delta int) {
	if delta > 32767 {
		delta = 32767
	} else if delta < -32768 {
		delta = -32768
	}
	c.enqueueInput(MsgMouse, encodeMouse(MouseEvent{Kind: MouseWheel, Delta: int16(delta)}))
}

// SendKey forwards one key transition.
func (c *Client) SendKey(k KeyEvent) {
	c.enqueueInput(MsgKey, encodeKey(k))
}

// SendQuality tells the host to switch capture quality (0 fluent, 1 balanced,
// 2 sharp).
func (c *Client) SendQuality(level int) {
	if level < 0 {
		level = 0
	} else if level > 2 {
		level = 2
	}
	c.enqueueInput(MsgQuality, []byte{byte(level)})
}

// SendStreamSettings asks the host for a specific capture width, JPEG quality
// and frame rate.
func (c *Client) SendStreamSettings(s StreamSettings) {
	c.enqueueInput(MsgStreamSettings, encodeStreamSettings(s))
}

// RequestKey asks the host for a fresh full frame, e.g. after the viewer has
// been laid out or when the picture is known to be stale.
func (c *Client) RequestKey() {
	c.requestKey()
}

// SendSAS asks the host to press Ctrl+Alt+Del. Only a host running as the
// system service can do it; others reply with a notice.
func (c *Client) SendSAS() {
	c.enqueueInput(MsgSAS, nil)
}

// SendMonitor asks the host to stream one monitor; -1 means the whole virtual
// desktop.
func (c *Client) SendMonitor(index int) {
	if index < -1 {
		index = -1
	} else if index > 32 {
		index = 32
	}
	c.enqueueInput(MsgSelectMonitor, []byte{byte(int8(index))})
}

var errNeedKey = errors.New("需要关键帧")

// applyFrame merges a full frame or a tile patch into the viewer framebuffer.
// The returned bitmap is reused by the next frame, so the caller has to copy
// it if the pixels must outlive the callback. A nil dirty slice means the whole
// frame has to be repainted.
func (c *Client) applyFrame(f Frame) (*Bitmap, []DirtyRect, error) {
	if f.Full {
		bmp, err := c.fullDec.decode(f.JPEG)
		if err != nil {
			return nil, nil, err
		}
		if c.frame == nil || c.frame.Width != bmp.Width || c.frame.Height != bmp.Height {
			c.frame = &Bitmap{
				Width:  bmp.Width,
				Height: bmp.Height,
				BGRA:   make([]byte, bmp.Width*bmp.Height*4),
			}
		}
		copy(c.frame.BGRA, bmp.BGRA)
		c.statsMu.Lock()
		c.width, c.height = bmp.Width, bmp.Height
		c.statsMu.Unlock()
		return c.frame, nil, nil
	}

	if c.frame == nil || c.frame.Width != f.Width || c.frame.Height != f.Height {
		// The host changed the capture size; wait for the full frame that
		// follows a quality change instead of drawing garbage.
		return nil, nil, errNeedKey
	}

	dirty := make([]DirtyRect, len(f.Tiles))
	ok := make([]bool, len(f.Tiles))
	errs := make([]error, len(f.Tiles))

	// Decoding dozens of tiles one after another made the picture appear block
	// by block after a click, so spread the work over the available cores.
	// Every worker owns its decoder because decoders reuse their buffers, and
	// the tiles patch disjoint framebuffer regions, so blitting from several
	// goroutines is safe.
	workers := runtime.GOMAXPROCS(0)
	if workers > tileDecodeWorkers {
		workers = tileDecodeWorkers
	}
	if workers > len(f.Tiles) {
		workers = len(f.Tiles)
	}

	if workers > 1 {
		index := make(chan int, len(f.Tiles))
		for i := range f.Tiles {
			index <- i
		}
		close(index)

		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				dec := &decoder{}
				for i := range index {
					t := f.Tiles[i]
					bmp, err := dec.decode(t.JPEG)
					if err != nil {
						errs[i] = err
						continue
					}
					dirty[i], ok[i] = blitTile(c.frame, t, bmp)
				}
			}()
		}
		wg.Wait()
	} else {
		for i, t := range f.Tiles {
			bmp, err := c.tileDec.decode(t.JPEG)
			if err != nil {
				return nil, nil, err
			}
			dirty[i], ok[i] = blitTile(c.frame, t, bmp)
		}
	}

	for _, err := range errs {
		if err != nil {
			return nil, nil, err
		}
	}

	out := make([]DirtyRect, 0, len(f.Tiles))
	for i := range f.Tiles {
		if ok[i] {
			out = append(out, dirty[i])
		}
	}
	return c.frame, out, nil
}

// tileDecodeWorkers caps how many tiles are decoded at the same time.
const tileDecodeWorkers = 8

// blitTile copies one decoded tile into the framebuffer and returns the region
// that changed.
func blitTile(frame *Bitmap, t Tile, bmp *Bitmap) (DirtyRect, bool) {
	w, h := t.W, t.H
	if w > bmp.Width {
		w = bmp.Width
	}
	if h > bmp.Height {
		h = bmp.Height
	}
	if t.X+w > frame.Width {
		w = frame.Width - t.X
	}
	if t.Y+h > frame.Height {
		h = frame.Height - t.Y
	}
	if w <= 0 || h <= 0 {
		return DirtyRect{}, false
	}
	for row := 0; row < h; row++ {
		src := row * bmp.Width * 4
		dst := (t.Y+row)*frame.Width*4 + t.X*4
		copy(frame.BGRA[dst:dst+w*4], bmp.BGRA[src:src+w*4])
	}
	return DirtyRect{X: t.X, Y: t.Y, W: w, H: h}, true
}

func (c *Client) requestKey() {
	c.enqueueImportant(MsgRequestKey, nil)
}

// Stats returns a snapshot of the current throughput numbers.
func (c *Client) Stats() Stats {
	// Read the UDP and video state before taking statsMu: the decoder path
	// holds videoMu and then takes statsMu, so taking them the other way
	// round here deadlocked the session (v1.14.0 to v1.15.0: the window
	// froze and the connection timed out after a minute or two).
	var us udpStats
	c.udpMu.Lock()
	if c.udp != nil {
		us = c.udp.asm.snapshot()
	}
	c.udpMu.Unlock()
	c.videoMu.Lock()
	live := c.udpLive && !c.udpOff
	c.videoMu.Unlock()

	c.statsMu.Lock()
	defer c.statsMu.Unlock()

	now := time.Now()
	if c.sampleTime.IsZero() {
		c.sampleTime = now
		c.sampleFrames = c.frames.Load()
		c.sampleBytes = c.bytes.Load()
	}
	if d := now.Sub(c.sampleTime); d >= 900*time.Millisecond {
		frames := c.frames.Load()
		bytes := c.bytes.Load()
		c.fps = float64(frames-c.sampleFrames) / d.Seconds()
		c.kbps = float64(bytes-c.sampleBytes) / 1024 / d.Seconds()
		c.sampleFrames = frames
		c.sampleBytes = bytes
		c.sampleTime = now
		if ms, n := c.decTimer.take(); n > 0 {
			c.decMs = ms
		} else {
			c.decMs = 0
		}
	}

	return Stats{
		UDP:         live,
		UDPRepaired: us.Repaired,
		UDPLost:     us.Lost,
		FPS:         c.fps,
		KBps:        c.kbps,
		RTT:         time.Duration(c.rttMs.Load()) * time.Millisecond,
		Width:       c.width,
		Height:      c.height,
		Host:        c.hostStats,
		HasHost:     !c.hostStatsAt.IsZero() && now.Sub(c.hostStatsAt) < 5*time.Second,
		DecodeMs:    c.decMs,
		Decoder:     c.decName,
		DecoderHW:   c.decHW,
	}
}

func clampU16(v int) uint16 {
	if v < 0 {
		return 0
	}
	if v > 65535 {
		return 65535
	}
	return uint16(v)
}

func normalizeErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrProtocol) {
		return ErrProtocol
	}
	if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, ErrClosed) {
		return ErrClosed
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return ErrTimeout
	}
	return err
}
