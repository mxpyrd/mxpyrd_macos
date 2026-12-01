// Package audiotest has synthetic devices for testing the sound pipeline
// without a sound card (wine has none): a loopback "capture" that plays a
// known test signal in real time, an output that records what it is given
// at a real-time pace, and a pass-through codec. Run measures latency and
// waveform agreement over a lossy, jittery simulated network.
package audiotest

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"sort"
	"sync"
	"time"

	"mxpyrd/internal/audio"
)

// Signal is the test signal: a 440 Hz + 1 kHz chord, gated on for 300 ms
// and off for 200 ms, so silence suppression and talk-spurt restarts are
// exercised and the delay can be found unambiguously.
func Signal(t float64) float64 {
	if math.Mod(t, 0.5) >= 0.3 {
		return 0
	}
	return 0.3*math.Sin(2*math.Pi*440*t) + 0.2*math.Sin(2*math.Pi*1000*t)
}

// SineCapture is an audio.Capture producing Signal in real time in the
// given format (left = right).
type SineCapture struct {
	F       audio.Format
	ID      string
	start   time.Time
	emitted int
	// Start is when sample 0 was "played".
	Start time.Time
	// FailAfter makes Read fail once this many frames were delivered
	// (simulates a removed device); 0 never fails.
	FailAfter int
}

func NewSineCapture(f audio.Format, id string) *SineCapture {
	now := time.Now()
	return &SineCapture{F: f, ID: id, start: now, Start: now}
}

func (s *SineCapture) Format() audio.Format { return s.F }
func (s *SineCapture) DeviceID() string     { return s.ID }
func (s *SineCapture) Close()               {}

func (s *SineCapture) Read() ([]byte, int, bool, error) {
	want := int(time.Since(s.start).Seconds()*float64(s.F.Rate)) - s.emitted
	if s.FailAfter > 0 && s.emitted >= s.FailAfter {
		return nil, 0, false, errors.New("device invalidated")
	}
	if want <= 0 {
		return nil, 0, false, nil
	}
	bpf := s.F.BytesPerFrame()
	buf := make([]byte, 0, want*bpf)
	for i := 0; i < want; i++ {
		v := Signal(float64(s.emitted+i) / float64(s.F.Rate))
		for c := 0; c < s.F.Channels; c++ {
			switch s.F.Kind {
			case audio.Int16:
				buf = binary.LittleEndian.AppendUint16(buf, uint16(int16(v*32767)))
			default:
				buf = binary.LittleEndian.AppendUint32(buf, math.Float32bits(float32(v)))
			}
		}
	}
	s.emitted += want
	return buf, want, false, nil
}

// RecordRender is an audio.Render that consumes at the real-time rate and
// records everything written (float32 or int16, first channel).
type RecordRender struct {
	F      audio.Format
	Buffer int

	mu      sync.Mutex
	start   time.Time
	written int
	rec     []float32
}

func NewRecordRender(f audio.Format) *RecordRender {
	return &RecordRender{F: f, Buffer: f.Rate / 10}
}

func (r *RecordRender) Format() audio.Format { return r.F }
func (r *RecordRender) BufferFrames() int    { return r.Buffer }
func (r *RecordRender) Close()               {}

func (r *RecordRender) consumed() int {
	if r.start.IsZero() {
		return 0
	}
	c := int(time.Since(r.start).Seconds() * float64(r.F.Rate))
	if c > r.written {
		// Starved: the device played silence meanwhile; keep the timeline.
		gap := c - r.written
		r.rec = append(r.rec, make([]float32, gap)...)
		r.written = c
	}
	return c
}

func (r *RecordRender) Padding() (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.written - r.consumed(), nil
}

func (r *RecordRender) Write(data []byte, frames int) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.start.IsZero() {
		r.start = time.Now()
	}
	r.consumed()
	bpf := r.F.BytesPerFrame()
	for i := 0; i < frames; i++ {
		off := i * bpf
		var v float32
		if r.F.Kind == audio.Int16 {
			v = float32(int16(binary.LittleEndian.Uint16(data[off:]))) / 32768
		} else {
			v = math.Float32frombits(binary.LittleEndian.Uint32(data[off:]))
		}
		r.rec = append(r.rec, v)
	}
	r.written += frames
	if r.written-r.consumed() > r.Buffer {
		return fmt.Errorf("render overflow: %d > %d", r.written-r.consumed(), r.Buffer)
	}
	return nil
}

// Recording returns the recorded samples and when sample 0 played.
func (r *RecordRender) Recording() ([]float32, time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]float32(nil), r.rec...), r.start
}

// MapCodec is a lossless stand-in for Opus: a "packet" is a 4-byte key to
// the frame kept in memory (one process only). FEC returns the frame the
// key before points to, like Opus's redundancy of the previous frame.
type MapCodec struct {
	mu     sync.Mutex
	frames map[uint32][]float32
	next   uint32
}

func (c *MapCodec) Name() string { return "map" }

func (c *MapCodec) NewEncoder(int) (audio.Encoder, error) { return mapEnc{c}, nil }
func (c *MapCodec) NewDecoder() (audio.Decoder, error)    { return mapDec{c}, nil }

type mapEnc struct{ c *MapCodec }

func (e mapEnc) Encode(pcm []float32, out []byte) (int, error) {
	e.c.mu.Lock()
	defer e.c.mu.Unlock()
	if e.c.frames == nil {
		e.c.frames = map[uint32][]float32{}
	}
	e.c.next++
	e.c.frames[e.c.next] = append([]float32(nil), pcm...)
	binary.BigEndian.PutUint32(out, e.c.next)
	return 4, nil
}
func (mapEnc) SetBitrate(int) {}
func (mapEnc) Close()         {}

type mapDec struct{ c *MapCodec }

func (d mapDec) Decode(pkt []byte, fec bool, pcm []float32) (int, error) {
	if len(pkt) < 4 {
		for i := range pcm {
			pcm[i] = 0
		}
		return audio.FrameSamples, nil
	}
	k := binary.BigEndian.Uint32(pkt)
	if fec {
		k--
	}
	d.c.mu.Lock()
	f := d.c.frames[k]
	d.c.mu.Unlock()
	copy(pcm, f)
	return audio.FrameSamples, nil
}
func (mapDec) Close() {}

// Network simulates the path between the two sides: each packet is lost
// with probability Loss and otherwise delayed by Base plus up to Jitter.
type Network struct {
	Loss   float64
	Base   time.Duration
	Jitter time.Duration
	Rand   *rand.Rand
	mu     sync.Mutex
}

// Send delivers pkt to deliver after the simulated delay (or drops it).
func (n *Network) Send(pkt []byte, deliver func([]byte)) {
	n.mu.Lock()
	lost := n.Rand.Float64() < n.Loss
	d := n.Base
	if n.Jitter > 0 {
		d += time.Duration(n.Rand.Int63n(int64(n.Jitter)))
	}
	n.mu.Unlock()
	if lost {
		return
	}
	cp := append([]byte(nil), pkt...)
	time.AfterFunc(d, func() { deliver(cp) })
}

// Result of comparing the played signal with the test signal.
type Result struct {
	DelayMs float64 // capture to loudspeaker
	SNRdB   float64 // over the gated-on parts, after aligning
	Samples int
}

func (r Result) String() string {
	return fmt.Sprintf("延迟 %.1f ms，信噪比 %.1f dB（%d 个样本）", r.DelayMs, r.SNRdB, r.Samples)
}

// Compare finds the delay of rec (played from recStart at rate) against
// Signal started at sigStart, and the SNR after alignment. The recording
// after the first second is cut into 1 s windows, each aligned on its own
// (a device underrun on a loaded test machine shifts the timeline), and the
// median window is reported.
func Compare(rec []float32, rate int, recStart, sigStart time.Time) Result {
	offset := recStart.Sub(sigStart).Seconds()
	skip := rate
	if len(rec) < skip+rate/2 {
		return Result{SNRdB: -100}
	}
	var res []Result
	for start := skip; start+rate/2 <= len(rec); start += rate {
		end := start + rate
		if end > len(rec) {
			end = len(rec)
		}
		res = append(res, compareWindow(rec[start:end], rate, offset+float64(start)/float64(rate)))
	}
	sort.Slice(res, func(i, j int) bool { return res[i].SNRdB < res[j].SNRdB })
	m := res[len(res)/2]
	m.Samples = len(rec) - skip
	return m
}

// compareWindow aligns one window whose first sample would be signal time
// t0 without delay.
func compareWindow(seg []float32, rate int, t0 float64) Result {
	at := func(i int, lag float64) float64 { return Signal(t0 + float64(i)/float64(rate) - lag) }
	corr := func(lag float64, step int) float64 {
		var num, ea, eb float64
		for i := 0; i < len(seg); i += step {
			a := at(i, lag)
			b := float64(seg[i])
			num += a * b
			ea += a * a
			eb += b * b
		}
		if ea == 0 || eb == 0 {
			return 0
		}
		return num / math.Sqrt(ea*eb)
	}
	best, bestLag := -1.0, 0.0
	for lag := 0.0; lag <= 0.5; lag += 0.00025 {
		if c := corr(lag, 4); c > best {
			best, bestLag = c, lag
		}
	}
	for lag := bestLag - 0.0005; lag <= bestLag+0.0005; lag += 1.0 / float64(rate) / 4 {
		if c := corr(lag, 1); c > best {
			best, bestLag = c, lag
		}
	}
	var ab, aa float64
	for i := range seg {
		a := at(i, bestLag)
		ab += a * float64(seg[i])
		aa += a * a
	}
	if aa == 0 {
		return Result{SNRdB: -100}
	}
	g := ab / aa
	var sig, noise float64
	for i := range seg {
		a := g * at(i, bestLag)
		e := float64(seg[i]) - a
		sig += a * a
		noise += e * e
	}
	snr := 100.0
	if noise > 0 {
		snr = 10 * math.Log10(sig/noise)
	}
	return Result{DelayMs: bestLag * 1000, SNRdB: snr, Samples: len(seg)}
}

// Run sends Signal through a Sender and a Player connected by net for d
// and compares what was played with what was captured.
func Run(codec audio.Codec, capFmt, renFmt audio.Format, net *Network, d time.Duration, logf func(string, ...interface{})) (Result, audio.PlayerStats, error) {
	capt := NewSineCapture(capFmt, "sine")
	ren := NewRecordRender(renFmt)
	b := &audio.Backend{
		OpenCapture: func() (audio.Capture, error) { return capt, nil },
		DefaultID:   func() (string, error) { return "sine", nil },
		OpenRender:  func() (audio.Render, error) { return ren, nil },
		Codec:       codec,
	}
	player := audio.StartPlayer(audio.PlayerConfig{Backend: b, Logf: logf})
	sender := audio.StartSender(audio.SenderConfig{Backend: b, Kbps: audio.KbpsDirect, Logf: logf,
		Out: func(pkt []byte) { net.Send(pkt, player.Push) }})
	time.Sleep(d)
	sender.Close()
	st := player.Stats()
	player.Close()
	rec, start := ren.Recording()
	if start.IsZero() {
		return Result{}, st, errors.New("nothing was played")
	}
	return Compare(rec, renFmt.Rate, start, capt.Start), st, nil
}
