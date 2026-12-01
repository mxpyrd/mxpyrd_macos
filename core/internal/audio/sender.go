package audio

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// State is what the host reports about its sound.
type State int

const (
	StateStarting State = iota
	StateActive         // capturing (packets flow while something plays)
	StateNoDevice       // no playback device / Windows Audio not running
)

// SenderConfig configures the host's capture and encode loop.
type SenderConfig struct {
	Backend *Backend
	Kbps    int
	// Out receives every packet (header + Opus frame, see AppendPacket).
	// It must not block for long.
	Out func(pkt []byte)
	// OnState reports StateActive / StateNoDevice changes.
	OnState func(State)
	Logf    func(format string, args ...interface{})
	// MuteLocal mutes this computer's speakers while capturing and restores
	// them afterwards.
	MuteLocal bool
	// Poll is how often the capture is read (default 10 ms); Retry how
	// often a missing device is looked for again (default 3 s); Check how
	// often the default device is compared (default 1 s).
	Poll, Retry, Check time.Duration
}

// Sender captures, encodes and emits packets until Close.
type Sender struct {
	cfg  SenderConfig
	kbps atomic.Int32
	stop chan struct{}
	done chan struct{}
	once sync.Once

	sent    atomic.Uint64
	bytes   atomic.Uint64
	silent  atomic.Uint64
	reopens atomic.Uint32
}

// hangoverFrames keeps sending this many silent frames after sound stops,
// so a fade-out is not cut off.
const hangoverFrames = 10

// StartSender starts the loop on its own goroutine.
func StartSender(cfg SenderConfig) *Sender {
	if cfg.Poll <= 0 {
		cfg.Poll = 10 * time.Millisecond
	}
	if cfg.Retry <= 0 {
		cfg.Retry = 3 * time.Second
	}
	if cfg.Check <= 0 {
		cfg.Check = time.Second
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...interface{}) {}
	}
	s := &Sender{cfg: cfg, stop: make(chan struct{}), done: make(chan struct{})}
	s.kbps.Store(int32(cfg.Kbps))
	go s.run()
	return s
}

// SetBitrate changes the Opus bitrate (takes effect on the next frame).
func (s *Sender) SetBitrate(kbps int) { s.kbps.Store(int32(kbps)) }

// Kbps is the configured bitrate.
func (s *Sender) Kbps() int { return int(s.kbps.Load()) }

// Close stops the loop and waits for it (the device is released).
func (s *Sender) Close() {
	s.once.Do(func() { close(s.stop) })
	<-s.done
}

// Counters reports packets and bytes sent and frames skipped as silence.
func (s *Sender) Counters() (packets, bytes, silent uint64) {
	return s.sent.Load(), s.bytes.Load(), s.silent.Load()
}

func (s *Sender) sleep(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-s.stop:
		return false
	case <-t.C:
		return true
	}
}

func (s *Sender) setState(st State, last *State) {
	if st == *last {
		return
	}
	*last = st
	if s.cfg.OnState != nil {
		s.cfg.OnState(st)
	}
}

func (s *Sender) run() {
	defer close(s.done)
	b := s.cfg.Backend
	if b.LockThread != nil {
		b.LockThread()
	}
	enc, err := b.Codec.NewEncoder(int(s.kbps.Load()))
	if err != nil {
		s.cfg.Logf("声音编码器初始化失败：%v", err)
		st := StateStarting
		s.setState(StateNoDevice, &st)
		<-s.stop
		return
	}
	defer enc.Close()
	encKbps := int(s.kbps.Load())

	state := StateStarting
	var seq uint16
	loggedMissing := false
	for {
		select {
		case <-s.stop:
			return
		default:
		}
		capt, err := b.OpenCapture()
		if err != nil {
			s.setState(StateNoDevice, &state)
			if !loggedMissing {
				loggedMissing = true
				if errors.Is(err, ErrNoDevice) {
					s.cfg.Logf("本机没有可用的播放设备（或 Windows Audio 服务未运行），声音暂不可用，每 %s 重试", s.cfg.Retry)
				} else {
					s.cfg.Logf("打开声音采集失败：%v，每 %s 重试", err, s.cfg.Retry)
				}
			}
			if !s.sleep(s.cfg.Retry) {
				return
			}
			continue
		}
		loggedMissing = false
		f := capt.Format()
		s.cfg.Logf("声音采集：默认播放设备 %d Hz %d 声道，Opus %d kbps，20 ms 一帧", f.Rate, f.Channels, encKbps)
		s.setState(StateActive, &state)
		restore := func() {}
		if s.cfg.MuteLocal && b.SetMute != nil {
			if prev, err := b.SetMute(true); err == nil {
				if !prev {
					restore = func() { _, _ = b.SetMute(false) }
				}
				s.cfg.Logf("远程期间本机已静音")
			} else {
				s.cfg.Logf("本机静音失败：%v", err)
			}
		}
		reason := s.capture(capt, enc, &encKbps, &seq)
		restore()
		capt.Close()
		if reason == "" {
			return
		}
		s.reopens.Add(1)
		s.cfg.Logf("声音采集重新打开：%s", reason)
		if !s.sleep(200 * time.Millisecond) {
			return
		}
	}
}

// capture runs one open device until it fails, the default device changes
// (returns the reason) or the sender stops (returns "").
func (s *Sender) capture(capt Capture, enc Encoder, encKbps *int, seq *uint16) string {
	f := capt.Format()
	if !f.valid() {
		return fmt.Sprintf("设备格式不支持（%d Hz %d 声道）", f.Rate, f.Channels)
	}
	rs := newResampler(f.Rate, SampleRate)
	var stereo, fifo []float32
	out := make([]byte, MaxPacket)
	frame := make([]float32, FrameSamples*Channels)
	silentRun := hangoverFrames + 1 // the first sound starts a talk spurt
	lastData := time.Now()
	lastCheck := time.Now()
	tick := time.NewTicker(s.cfg.Poll)
	defer tick.Stop()
	for {
		select {
		case <-s.stop:
			return ""
		case <-tick.C:
		}
		for {
			data, frames, silent, err := capt.Read()
			if err != nil {
				return fmt.Sprintf("读取失败（%v）", err)
			}
			if frames == 0 {
				break
			}
			lastData = time.Now()
			stereo = toStereo(stereo[:0], f, data, frames, silent)
			fifo = rs.process(fifo, stereo)
		}
		if time.Since(lastData) > 3*FrameMs*time.Millisecond {
			// Nothing plays: the loopback delivers no data at all. The
			// next sound starts a new talk spurt.
			silentRun = hangoverFrames + 1
		}
		if k := int(s.kbps.Load()); k != *encKbps {
			enc.SetBitrate(k)
			*encKbps = k
		}
		for len(fifo) >= len(frame) {
			copy(frame, fifo)
			fifo = fifo[:copy(fifo, fifo[len(frame):])]
			if peak(frame) < silenceThreshold {
				silentRun++
			} else {
				if silentRun > hangoverFrames {
					silentRun = -1 // marker below
				} else {
					silentRun = 0
				}
			}
			if silentRun > hangoverFrames {
				s.silent.Add(1)
				continue
			}
			marker := silentRun < 0
			if marker {
				silentRun = 0
			}
			n, err := enc.Encode(frame, out)
			if err != nil || n <= 0 {
				continue
			}
			pkt := AppendPacket(make([]byte, 0, PacketHeader+n), *seq, marker, out[:n])
			*seq++
			s.sent.Add(1)
			s.bytes.Add(uint64(len(pkt)))
			s.cfg.Out(pkt)
		}
		if s.cfg.Backend.DefaultID != nil && time.Since(lastCheck) >= s.cfg.Check {
			lastCheck = time.Now()
			id, err := s.cfg.Backend.DefaultID()
			if err != nil {
				return "默认播放设备已移除"
			}
			if id != capt.DeviceID() {
				return "默认播放设备已切换"
			}
		}
	}
}
