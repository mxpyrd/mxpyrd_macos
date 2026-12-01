//go:build cgo && (ffmpeg || opus)

package session

import (
	"math/rand"
	"sync"
	"testing"
	"time"

	"mxpyrd/internal/audio/opus"
)

// TestAudioOpusSession runs the synthetic chord through a real session with
// libopus, over UDP with 5% of the datagrams dropped.
func TestAudioOpusSession(t *testing.T) {
	var mu sync.Mutex
	rng := rand.New(rand.NewSource(5))
	drop := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return rng.Intn(100) < 5
	}
	for _, udp := range []bool{false, true} {
		var d func() bool
		label := "Opus 会话，TCP 控制通道"
		if udp {
			d = drop
			label = "Opus 会话，UDP 丢包 5%"
		}
		r := startAudioSession(t, audioSetup{codec: opus.Codec{}, udp: udp, drop: d, hostAudio: true, viewerAudio: true, allow: true, enabled: true})
		if udp {
			waitLog(t, r.logs, "画面改走 UDP", 5*time.Second)
		}
		waitAudioState(t, r.client, AudioOn, 3*time.Second)
		time.Sleep(4 * time.Second)
		res := checkPlayed(t, r, label)
		st := r.client.AudioStatus()
		t.Logf("%s：收到 %d 包，FEC %d，隐藏 %d，缓冲 %d ms", label, st.Player.Packets, st.Player.FEC, st.Player.Lost, st.Player.BufferMs)
		if res.SNRdB < 6 || res.DelayMs > 250 {
			t.Fatalf("bad result %s", res)
		}
		r.client.Close()
		r.host.Stop()
	}
}
