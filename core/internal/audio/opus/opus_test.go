//go:build cgo && (ffmpeg || opus)

package opus_test

import (
	"math/rand"
	"testing"
	"time"

	"mxpyrd/internal/audio"
	"mxpyrd/internal/audio/audiotest"
	"mxpyrd/internal/audio/opus"
)

// TestOpusPipeline runs the synthetic chord through real libopus (in-band
// FEC on) over a clean and a lossy network and reports delay and SNR.
func TestOpusPipeline(t *testing.T) {
	t.Logf("libopus %s", opus.Version())
	for _, c := range []struct {
		name   string
		loss   float64
		jitter time.Duration
		minSNR float64
	}{
		{"直连无丢包", 0, 5 * time.Millisecond, 12},
		{"丢包 5% 抖动 20 ms", 0.05, 20 * time.Millisecond, 6},
		{"丢包 15% 抖动 30 ms", 0.15, 30 * time.Millisecond, 2},
	} {
		net := &audiotest.Network{Loss: c.loss, Base: 5 * time.Millisecond, Jitter: c.jitter, Rand: rand.New(rand.NewSource(7))}
		res, st, err := audiotest.Run(opus.Codec{},
			audio.Format{Rate: 48000, Channels: 2, Kind: audio.Float32},
			audio.Format{Rate: 48000, Channels: 2, Kind: audio.Float32}, net, 4*time.Second, func(string, ...interface{}) {})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("Opus %s：%s；收到 %d 包，FEC 修复 %d，隐藏 %d，欠载 %d，抖动估计 %.1f ms",
			c.name, res, st.Packets, st.FEC, st.Lost, st.Underruns, st.JitterMs)
		if res.SNRdB < c.minSNR {
			t.Errorf("%s: SNR %.1f dB < %.1f", c.name, res.SNRdB, c.minSNR)
		}
		if res.DelayMs > 250 {
			t.Errorf("%s: delay %.1f ms", c.name, res.DelayMs)
		}
	}
}

func TestOpusBitrate(t *testing.T) {
	enc, err := opus.Codec{}.NewEncoder(audio.KbpsRelay)
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	pcm := make([]float32, audio.FrameSamples*audio.Channels)
	out := make([]byte, audio.MaxPacket)
	total := 0
	for f := 0; f < 100; f++ {
		for i := 0; i < audio.FrameSamples; i++ {
			v := float32(audiotest.Signal(float64(f*audio.FrameSamples+i) / audio.SampleRate))
			if v == 0 {
				v = 0.2 * float32((i*7919)%200-100) / 100 // noise during the gaps
			}
			pcm[2*i], pcm[2*i+1] = v, v
		}
		n, err := enc.Encode(pcm, out)
		if err != nil {
			t.Fatal(err)
		}
		total += n
	}
	kbps := float64(total) * 8 / 2.0 / 1000
	t.Logf("32 kbps 设定，实测 %.1f kbps", kbps)
	if kbps > 40 {
		t.Fatalf("bitrate %.1f kbps", kbps)
	}
}
