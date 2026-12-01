//go:build cgo && opus

package mxpyrdcore

import (
	"encoding/binary"
	"math"
	"sync"
	"testing"
	"time"

	"mxpyrd/internal/audio"
)

// fakeOut is a native output that "plays" 48 frames per millisecond.
type fakeOut struct {
	mu     sync.Mutex
	queued int
	peak   float32
	opened bool
	start  time.Time
	played int
}

func (f *fakeOut) Open() string      { f.opened = true; f.start = time.Now(); return "" }
func (f *fakeOut) BufferFrames() int { return 12000 }
func (f *fakeOut) drain() {
	el := int(time.Since(f.start).Milliseconds()) * 48
	d := el - f.played
	if d > f.queued {
		d = f.queued
	}
	f.queued -= d
	f.played += d
}
func (f *fakeOut) Queued() int { f.mu.Lock(); defer f.mu.Unlock(); f.drain(); return f.queued }
func (f *fakeOut) Write(b []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := 0; i+4 <= len(b); i += 4 {
		v := float32(math.Abs(float64(math.Float32frombits(binary.LittleEndian.Uint32(b[i:])))))
		if v > f.peak {
			f.peak = v
		}
	}
	f.queued += len(b) / 8
}
func (f *fakeOut) Close() {}

// TestNativeOutputPlaysOpus encodes a tone with libopus, feeds the packets
// to the player through the native output adapter and checks sound comes out.
func TestNativeOutputPlaysOpus(t *testing.T) {
	out := &fakeOut{}
	s := &Session{}
	s.SetAudioOutput(out)
	b := s.audioBackend()
	if b == nil {
		t.Fatal("no backend")
	}
	enc, err := b.Codec.NewEncoder(64)
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	p := audio.StartPlayer(audio.PlayerConfig{Backend: b})
	defer p.Close()
	pcm := make([]float32, audio.FrameSamples*audio.Channels)
	buf := make([]byte, audio.MaxPacket)
	for f := 0; f < 50; f++ {
		for i := 0; i < audio.FrameSamples; i++ {
			v := float32(0.5 * math.Sin(2*math.Pi*440*float64(f*audio.FrameSamples+i)/audio.SampleRate))
			pcm[i*2], pcm[i*2+1] = v, v
		}
		n, err := enc.Encode(pcm, buf)
		if err != nil {
			t.Fatal(err)
		}
		p.Push(audio.AppendPacket(nil, uint16(f), f == 0, buf[:n]))
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	out.mu.Lock()
	defer out.mu.Unlock()
	if !out.opened || out.peak < 0.2 {
		t.Fatalf("opened=%v peak=%.3f", out.opened, out.peak)
	}
	t.Logf("peak %.3f, stats %+v", out.peak, p.Stats())
}
