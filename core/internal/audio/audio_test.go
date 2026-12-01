package audio_test

import (
	"math"
	"math/rand"
	"testing"
	"time"

	"mxpyrd/internal/audio"
	"mxpyrd/internal/audio/audiotest"
)

func TestPacketRoundTrip(t *testing.T) {
	p := audio.AppendPacket(nil, 65535, true, []byte{1, 2, 3})
	seq, marker, frame, ok := audio.ParsePacket(p)
	if !ok || seq != 65535 || !marker || len(frame) != 3 {
		t.Fatalf("got %v %v %v %v", seq, marker, frame, ok)
	}
	if _, _, _, ok := audio.ParsePacket(p[:3]); ok {
		t.Fatal("empty frame accepted")
	}
}

func TestPipelineLossless(t *testing.T) {
	net := &audiotest.Network{Base: 5 * time.Millisecond, Jitter: 10 * time.Millisecond, Rand: rand.New(rand.NewSource(1))}
	res, st, err := audiotest.Run(&audiotest.MapCodec{},
		audio.Format{Rate: 44100, Channels: 2, Kind: audio.Float32},
		audio.Format{Rate: 48000, Channels: 2, Kind: audio.Float32}, net, 3*time.Second, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("44.1k float 采集 → 48k 播放，无丢包：%s；%+v", res, st)
	if res.SNRdB < 25 {
		t.Fatalf("SNR %.1f dB too low", res.SNRdB)
	}
	if res.DelayMs < 30 || res.DelayMs > 200 {
		t.Fatalf("delay %.1f ms out of range", res.DelayMs)
	}
}

func TestPipelineLossFEC(t *testing.T) {
	net := &audiotest.Network{Loss: 0.05, Base: 5 * time.Millisecond, Jitter: 20 * time.Millisecond, Rand: rand.New(rand.NewSource(2))}
	res, st, err := audiotest.Run(&audiotest.MapCodec{},
		audio.Format{Rate: 48000, Channels: 2, Kind: audio.Int16},
		audio.Format{Rate: 44100, Channels: 1, Kind: audio.Int16}, net, 3*time.Second, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("48k int16 采集 → 44.1k 单声道播放，丢包 5%%、抖动 20 ms：%s；%+v", res, st)
	if st.FEC == 0 {
		t.Fatal("no FEC recovery happened")
	}
	if res.SNRdB < 10 {
		t.Fatalf("SNR %.1f dB too low", res.SNRdB)
	}
}

func TestSilenceNotSent(t *testing.T) {
	// A capture that only ever plays zeros sends nothing.
	capt := &zeroCapture{start: time.Now()}
	sent := 0
	b := &audio.Backend{OpenCapture: func() (audio.Capture, error) { return capt, nil }, Codec: &audiotest.MapCodec{}}
	s := audio.StartSender(audio.SenderConfig{Backend: b, Kbps: 64, Out: func([]byte) { sent++ }})
	time.Sleep(500 * time.Millisecond)
	s.Close()
	_, _, silent := s.Counters()
	if sent != 0 || silent == 0 {
		t.Fatalf("sent %d packets of silence (silent frames %d)", sent, silent)
	}
}

func TestNoDeviceRetries(t *testing.T) {
	opens := 0
	states := []audio.State{}
	b := &audio.Backend{OpenCapture: func() (audio.Capture, error) { opens++; return nil, audio.ErrNoDevice }, Codec: &audiotest.MapCodec{}}
	s := audio.StartSender(audio.SenderConfig{Backend: b, Kbps: 64, Out: func([]byte) {}, Retry: 50 * time.Millisecond,
		OnState: func(st audio.State) { states = append(states, st) }})
	time.Sleep(300 * time.Millisecond)
	s.Close()
	if opens < 3 || len(states) != 1 || states[0] != audio.StateNoDevice {
		t.Fatalf("opens %d states %v", opens, states)
	}
}

func TestDeviceSwitchReopens(t *testing.T) {
	id := "a"
	opens := 0
	b := &audio.Backend{
		OpenCapture: func() (audio.Capture, error) {
			opens++
			return audiotest.NewSineCapture(audio.Format{Rate: 48000, Channels: 2}, id), nil
		},
		DefaultID: func() (string, error) { return id, nil },
		Codec:     &audiotest.MapCodec{},
	}
	s := audio.StartSender(audio.SenderConfig{Backend: b, Kbps: 64, Out: func([]byte) {}, Check: 20 * time.Millisecond})
	time.Sleep(100 * time.Millisecond)
	id = "b"
	time.Sleep(400 * time.Millisecond)
	s.Close()
	if opens != 2 {
		t.Fatalf("opens = %d, want 2", opens)
	}
}

type zeroCapture struct {
	start time.Time
	n     int
}

func (z *zeroCapture) Format() audio.Format { return audio.Format{Rate: 48000, Channels: 2} }
func (z *zeroCapture) DeviceID() string     { return "z" }
func (z *zeroCapture) Close()               {}
func (z *zeroCapture) Read() ([]byte, int, bool, error) {
	want := int(time.Since(z.start).Seconds()*48000) - z.n
	if want <= 0 {
		return nil, 0, false, nil
	}
	z.n += want
	return make([]byte, want*8), want, want%2 == 0, nil
}

func TestCompareFindsDelay(t *testing.T) {
	rate := 48000
	start := time.Now()
	rec := make([]float32, 3*rate)
	for i := range rec {
		rec[i] = float32(0.5 * audiotest.Signal(float64(i)/float64(rate)-0.08))
	}
	r := audiotest.Compare(rec, rate, start, start)
	if math.Abs(r.DelayMs-80) > 0.1 || r.SNRdB < 60 {
		t.Fatalf("%s", r)
	}
}
