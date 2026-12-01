package audio

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// Jitter buffer: packets are queued by sequence number and decoded only
// once JitterMinFrames (40 ms) are waiting, or JitterMaxFrames (60 ms) when
// the measured arrival jitter is high. A missing packet is rebuilt from the
// next packet's in-band FEC, or concealed when that one is missing too. A
// queue that keeps growing (the two clocks drift, or a burst arrived) drops
// a frame to stay near the target.
const (
	JitterMinFrames = 2
	JitterMaxFrames = 3
	// dropAbove frames waiting beyond the target drop one.
	dropAbove = 3
	maxQueue  = 50
)

// jitterBuffer holds received packets; it is used under Player.mu.
type jitterBuffer struct {
	q        map[uint16][]byte
	next     uint16
	playing  bool
	lastArr  time.Time
	jitterMs float64

	lost, fec, late, dropped, underruns uint64
}

func newJitterBuffer() *jitterBuffer { return &jitterBuffer{q: map[uint16][]byte{}} }

func seqLess(a, b uint16) bool { return int16(a-b) < 0 }

func (j *jitterBuffer) target() int {
	if j.jitterMs > 8 {
		return JitterMaxFrames
	}
	return JitterMinFrames
}

// push queues one packet.
func (j *jitterBuffer) push(seq uint16, marker bool, frame []byte, now time.Time) {
	if !j.lastArr.IsZero() {
		d := now.Sub(j.lastArr).Seconds()*1000 - FrameMs
		if d < 0 {
			d = -d
		}
		if d > 200 {
			d = 200 // a pause in the sound, not jitter
		}
		j.jitterMs += (d - j.jitterMs) / 16
	}
	j.lastArr = now
	if j.playing && seqLess(seq, j.next) {
		j.late++
		return
	}
	if marker && j.playing && len(j.q) == 0 {
		// A new talk spurt after silence: build the buffer up again.
		j.playing = false
	}
	if len(j.q) >= maxQueue {
		return
	}
	j.q[seq] = append([]byte(nil), frame...)
}

func (j *jitterBuffer) oldest() uint16 {
	first := true
	var m uint16
	for s := range j.q {
		if first || seqLess(s, m) {
			m, first = s, false
		}
	}
	return m
}

// pop returns what to decode next: a packet, a FEC packet (decode the lost
// frame from it), a concealment (pkt nil, ok) or nothing (ok false: play
// silence, the buffer is empty or still filling).
func (j *jitterBuffer) pop() (pkt []byte, fec bool, ok bool) {
	if !j.playing {
		if len(j.q) < j.target() {
			return nil, false, false
		}
		j.playing = true
		j.next = j.oldest()
	}
	if len(j.q) == 0 {
		j.playing = false
		j.underruns++
		return nil, false, false
	}
	for len(j.q) > j.target()+dropAbove {
		if _, had := j.q[j.next]; had {
			delete(j.q, j.next)
		}
		j.dropped++
		j.next++
	}
	s := j.next
	j.next++
	if p, had := j.q[s]; had {
		delete(j.q, s)
		return p, false, true
	}
	if p, had := j.q[s+1]; had {
		j.fec++
		return p, true, true // stays queued for its own turn
	}
	j.lost++
	return nil, false, true
}

// queuedMs is the audio waiting in the buffer.
func (j *jitterBuffer) queuedMs() int { return len(j.q) * FrameMs }

// PlayerStats is a snapshot for the status bar.
type PlayerStats struct {
	Playing   bool    // sound is coming out
	Device    bool    // the local output device is open
	BufferMs  int     // jitter buffer + device queue
	JitterMs  float64 // arrival jitter estimate
	Packets   uint64
	Lost      uint64 // concealed
	FEC       uint64 // rebuilt from the next packet
	Late      uint64
	Underruns uint64
}

// Player decodes packets and plays them on the local output device.
type Player struct {
	b    *Backend
	logf func(string, ...interface{})

	mu  sync.Mutex
	jb  *jitterBuffer
	pkt uint64

	devOpen   atomic.Bool
	devQueued atomic.Int32 // ms in the device buffer
	sounding  atomic.Bool

	stop chan struct{}
	done chan struct{}
	once sync.Once

	// OnDevice reports whether the local output device could be opened
	// (false: this computer has no playback device).
	onDevice func(ok bool)
	// tick is the render loop period (tests may shorten it).
	tick time.Duration
	// fill is how much the device buffer is kept filled.
	fill time.Duration
}

// PlayerConfig configures a Player.
type PlayerConfig struct {
	Backend  *Backend
	Logf     func(format string, args ...interface{})
	OnDevice func(ok bool)
}

// StartPlayer starts the render loop on its own goroutine.
func StartPlayer(cfg PlayerConfig) *Player {
	p := &Player{b: cfg.Backend, logf: cfg.Logf, jb: newJitterBuffer(), stop: make(chan struct{}),
		done: make(chan struct{}), onDevice: cfg.OnDevice, tick: 5 * time.Millisecond, fill: 20 * time.Millisecond}
	if p.logf == nil {
		p.logf = func(string, ...interface{}) {}
	}
	go p.run()
	return p
}

// Push hands the player one received packet (any goroutine).
func (p *Player) Push(b []byte) {
	seq, marker, frame, ok := ParsePacket(b)
	if !ok {
		return
	}
	p.mu.Lock()
	p.pkt++
	p.jb.push(seq, marker, frame, time.Now())
	p.mu.Unlock()
}

// Close stops playback and releases the device.
func (p *Player) Close() {
	p.once.Do(func() { close(p.stop) })
	<-p.done
}

// Stats returns a snapshot.
func (p *Player) Stats() PlayerStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return PlayerStats{
		Playing: p.sounding.Load(), Device: p.devOpen.Load(),
		BufferMs: p.jb.queuedMs() + int(p.devQueued.Load()), JitterMs: p.jb.jitterMs,
		Packets: p.pkt, Lost: p.jb.lost, FEC: p.jb.fec, Late: p.jb.late, Underruns: p.jb.underruns,
	}
}

func (p *Player) sleep(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-p.stop:
		return false
	case <-t.C:
		return true
	}
}

// nextFrame decodes the next 20 ms (48 kHz stereo) into pcm; false means
// silence.
func (p *Player) nextFrame(dec Decoder, pcm []float32) bool {
	p.mu.Lock()
	pkt, fec, ok := p.jb.pop()
	p.mu.Unlock()
	if !ok {
		return false
	}
	n, err := dec.Decode(pkt, fec, pcm)
	if err != nil || n <= 0 {
		return false
	}
	for i := n * Channels; i < len(pcm); i++ {
		pcm[i] = 0
	}
	return true
}

var errClosed = errors.New("closed")

func (p *Player) run() {
	defer close(p.done)
	if p.b.LockThread != nil {
		p.b.LockThread()
	}
	dec, err := p.b.Codec.NewDecoder()
	if err != nil {
		p.logf("声音解码器初始化失败：%v", err)
		<-p.stop
		return
	}
	defer dec.Close()
	reported := 0 // 1 ok, -1 failed
	for {
		r, err := p.b.OpenRender()
		if err != nil {
			if reported != -1 {
				reported = -1
				p.logf("本机没有可用的播放设备，对方的声音无法播放（%v）", err)
				if p.onDevice != nil {
					p.onDevice(false)
				}
			}
			if !p.sleep(5 * time.Second) {
				return
			}
			continue
		}
		if reported != 1 {
			reported = 1
			if p.onDevice != nil {
				p.onDevice(true)
			}
		}
		f := r.Format()
		p.logf("声音播放：本机默认播放设备 %d Hz %d 声道，缓冲 %d-%d ms", f.Rate, f.Channels, JitterMinFrames*FrameMs, JitterMaxFrames*FrameMs)
		p.devOpen.Store(true)
		err = p.render(r, dec)
		p.devOpen.Store(false)
		p.sounding.Store(false)
		r.Close()
		if errors.Is(err, errClosed) {
			return
		}
		p.logf("声音播放设备出错（%v），重新打开", err)
		if !p.sleep(200 * time.Millisecond) {
			return
		}
	}
}

func (p *Player) render(r Render, dec Decoder) error {
	f := r.Format()
	if !f.valid() {
		return errors.New("设备格式不支持")
	}
	rs := newResampler(SampleRate, f.Rate)
	pcm := make([]float32, FrameSamples*Channels)
	silence := make([]float32, FrameSamples*Channels)
	var dev []float32 // resampled stereo waiting for the device
	var buf []byte
	fillFrames := int(int64(f.Rate) * int64(p.fill) / int64(time.Second))
	chunk := f.Rate / 100 // write 10 ms at a time
	if max := r.BufferFrames() - chunk; fillFrames > max {
		fillFrames = max
	}
	if fillFrames < chunk {
		fillFrames = chunk
	}
	t := time.NewTicker(p.tick)
	defer t.Stop()
	for {
		select {
		case <-p.stop:
			return errClosed
		case <-t.C:
		}
		pad, err := r.Padding()
		if err != nil {
			return err
		}
		for pad < fillFrames {
			if len(dev)/2 < chunk {
				src := silence
				if p.nextFrame(dec, pcm) {
					src = pcm
					p.sounding.Store(true)
				} else {
					p.sounding.Store(false)
				}
				dev = rs.process(dev, src)
				continue
			}
			buf = fromStereo(buf[:0], f, dev[:chunk*2])
			if err := r.Write(buf, chunk); err != nil {
				return err
			}
			dev = dev[:copy(dev, dev[chunk*2:])]
			pad += chunk
		}
		p.devQueued.Store(int32((pad + len(dev)/2) * 1000 / f.Rate))
	}
}
