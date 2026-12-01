package session

import (
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"mxpyrd/internal/audio"
	"mxpyrd/internal/audio/audiotest"
)

type audioRun struct {
	host    *Host
	client  *Client
	capt    *audiotest.SineCapture
	ren     *audiotest.RecordRender
	logs    chan string
	noDev   atomic.Bool
	hostLog []string
}

type audioSetup struct {
	codec       audio.Codec
	udp         bool
	hostAudio   bool // host has a sound backend
	viewerAudio bool // viewer has one
	allow       bool
	enabled     bool
	noDevice    bool
	drop        func() bool
}

func startAudioSession(t *testing.T, s audioSetup) *audioRun {
	t.Helper()
	if s.codec == nil {
		s.codec = &audiotest.MapCodec{}
	}
	r := &audioRun{logs: make(chan string, 1024)}
	r.capt = audiotest.NewSineCapture(audio.Format{Rate: 48000, Channels: 2, Kind: audio.Float32}, "dev")
	r.ren = audiotest.NewRecordRender(audio.Format{Rate: 48000, Channels: 2, Kind: audio.Float32})
	logf := func(format string, args ...interface{}) {
		t.Logf(format, args...)
		select {
		case r.logs <- format:
		default:
		}
	}
	src := &fakeSource{img: testImage(320, 240)}
	hv := &fakeVideo{encCaps: CodecCapH264}
	vv := &fakeVideo{decCaps: CodecCapH264}
	hookUDP = func(h *Host) {
		h.opts.NoUDP = !s.udp
		h.testUDPDrop = s.drop
	}
	t.Cleanup(func() { hookUDP = nil })
	opts := HostOptions{Password: "pw-123456", Logf: logf, Video: hv, AllowAudio: s.allow}
	if s.hostAudio {
		opts.Audio = &audio.Backend{
			OpenCapture: func() (audio.Capture, error) {
				if s.noDevice {
					return nil, audio.ErrNoDevice
				}
				return r.capt, nil
			},
			DefaultID: func() (string, error) { return "dev", nil },
			Codec:     s.codec,
		}
	}
	host := NewHost(src, &fakeSink{}, opts)
	if err := host.Start("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	copts := ClientOptions{Logf: logf, Video: vv, NoUDP: !s.udp, AudioEnabled: s.enabled}
	if s.viewerAudio {
		copts.Audio = &audio.Backend{
			OpenRender: func() (audio.Render, error) { return r.ren, nil },
			Codec:      s.codec,
		}
	}
	client, err := Dial(host.Addr(), "pw-123456", copts)
	if err != nil {
		host.Stop()
		t.Fatal(err)
	}
	client.Start()
	t.Cleanup(func() {
		client.Close()
		host.Stop()
	})
	r.host, r.client = host, client
	return r
}

func (r *audioRun) session() *hostSession {
	r.host.mu.Lock()
	defer r.host.mu.Unlock()
	return r.host.sess
}

func waitAudioState(t *testing.T, c *Client, want AudioState, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if st := c.AudioStatus(); st.Answered && st.State == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("audio state %d, want %d", c.AudioStatus().State, want)
}

func checkPlayed(t *testing.T, r *audioRun, label string) audiotest.Result {
	t.Helper()
	rec, start := r.ren.Recording()
	if start.IsZero() {
		t.Fatalf("%s: nothing played", label)
	}
	res := audiotest.Compare(rec, 48000, start, r.capt.Start)
	t.Logf("%s：%s", label, res)
	return res
}

func TestAudioOverStream(t *testing.T) {
	r := startAudioSession(t, audioSetup{hostAudio: true, viewerAudio: true, allow: true, enabled: true})
	waitAudioState(t, r.client, AudioOn, 3*time.Second)
	time.Sleep(3 * time.Second)
	hs := r.session()
	if hs.audioTCP.Load() == 0 || hs.audioUDP.Load() != 0 {
		t.Fatalf("stream %d udp %d", hs.audioTCP.Load(), hs.audioUDP.Load())
	}
	if k := hs.audioKbps.Load(); k != audio.KbpsDirect {
		t.Fatalf("kbps %d", k)
	}
	res := checkPlayed(t, r, "声音走 TCP 控制通道")
	if res.SNRdB < 25 || res.DelayMs > 250 {
		t.Fatalf("bad result %s", res)
	}
}

func TestAudioOverUDP(t *testing.T) {
	r := startAudioSession(t, audioSetup{udp: true, hostAudio: true, viewerAudio: true, allow: true, enabled: true})
	waitLog(t, r.logs, "画面改走 UDP", 5*time.Second)
	waitAudioState(t, r.client, AudioOn, 3*time.Second)
	time.Sleep(3 * time.Second)
	hs := r.session()
	if hs.audioUDP.Load() == 0 {
		t.Fatalf("no sound over UDP (stream %d)", hs.audioTCP.Load())
	}
	if !r.client.AudioStatus().UDP {
		t.Fatal("viewer did not see UDP sound")
	}
	res := checkPlayed(t, r, "声音走 UDP（与画面共用）")
	if res.SNRdB < 25 || res.DelayMs > 250 {
		t.Fatalf("bad result %s", res)
	}
}

func TestAudioDeniedThenAllowedThenOff(t *testing.T) {
	r := startAudioSession(t, audioSetup{hostAudio: true, viewerAudio: true, allow: false, enabled: true})
	waitAudioState(t, r.client, AudioDenied, 3*time.Second)
	if r.host.SessionAudio() {
		t.Fatal("session audio should be off")
	}
	r.host.SetSessionAudio(true) // the panel's 声音 switch
	waitAudioState(t, r.client, AudioOn, 3*time.Second)
	r.client.SetAudioEnabled(false) // the viewer's toolbar
	waitAudioState(t, r.client, AudioOff, 3*time.Second)
	time.Sleep(100 * time.Millisecond)
	hs := r.session()
	hs.audioMu.Lock()
	running := hs.sender != nil
	hs.audioMu.Unlock()
	if running || hs.audioKbps.Load() != 0 {
		t.Fatal("capture still running after the viewer turned sound off")
	}
	r.client.SetAudioEnabled(true)
	waitAudioState(t, r.client, AudioOn, 3*time.Second)
	r.host.SetAllowAudio(false) // the settings switch applies at once
	waitAudioState(t, r.client, AudioDenied, 3*time.Second)
}

func TestAudioNoDevice(t *testing.T) {
	r := startAudioSession(t, audioSetup{hostAudio: true, viewerAudio: true, allow: true, enabled: true, noDevice: true})
	waitAudioState(t, r.client, AudioNoDevice, 3*time.Second)
	// The session keeps working.
	time.Sleep(200 * time.Millisecond)
	select {
	case <-r.client.Done():
		t.Fatal("session closed")
	default:
	}
}

func TestAudioOldHostUnsupported(t *testing.T) {
	r := startAudioSession(t, audioSetup{hostAudio: false, viewerAudio: true, allow: true, enabled: true})
	waitAudioState(t, r.client, AudioUnsupported, 3*time.Second)
}

func TestAudioViewerWithoutSound(t *testing.T) {
	r := startAudioSession(t, audioSetup{hostAudio: true, viewerAudio: false, allow: true, enabled: true})
	time.Sleep(500 * time.Millisecond)
	hs := r.session()
	if hs.audioAsked.Load() {
		t.Fatal("a viewer without sound support asked for sound")
	}
	hs.audioMu.Lock()
	defer hs.audioMu.Unlock()
	if hs.sender != nil {
		t.Fatal("host captures for a viewer that cannot play")
	}
}

func TestAudioStateCodec(t *testing.T) {
	st, k, ok := decodeAudioState(encodeAudioState(AudioOn, 64))
	if !ok || st != AudioOn || k != 64 {
		t.Fatal(st, k, ok)
	}
	if _, _, ok := decodeAudioState([]byte{1}); ok {
		t.Fatal("short accepted")
	}
}

type pathConn struct{ fakeAddrConn }

func (pathConn) Path() string { return "relay" }

type fakeAddrConn struct{}

func TestIsRelayed(t *testing.T) {
	if !isRelayed(pathConn{}) || isRelayed(fakeAddrConn{}) {
		t.Fatal("relay detection")
	}
	_ = strings.TrimSpace
}

type relayConn struct{ net.Conn }

func (relayConn) Path() string { return "relay" }

type relayListener struct{ net.Listener }

func (l relayListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return relayConn{c}, nil
}

// TestAudioRelayBitrate: through the relay the sound drops to 32 kbps and
// is taken out of the viewer's video bitrate cap.
func TestAudioRelayBitrate(t *testing.T) {
	capt := audiotest.NewSineCapture(audio.Format{Rate: 48000, Channels: 2}, "dev")
	ren := audiotest.NewRecordRender(audio.Format{Rate: 48000, Channels: 2})
	codec := &audiotest.MapCodec{}
	host := NewHost(&fakeSource{img: testImage(320, 240)}, &fakeSink{}, HostOptions{Password: "pw-123456", Logf: t.Logf,
		AllowAudio: true, Audio: &audio.Backend{OpenCapture: func() (audio.Capture, error) { return capt, nil }, Codec: codec}})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := host.Serve(relayListener{ln}); err != nil {
		t.Fatal(err)
	}
	defer host.Stop()
	client, err := Dial(ln.Addr().String(), "pw-123456", ClientOptions{Logf: t.Logf, AudioEnabled: true,
		Audio: &audio.Backend{OpenRender: func() (audio.Render, error) { return ren, nil }, Codec: codec}})
	if err != nil {
		t.Fatal(err)
	}
	client.Start()
	defer client.Close()
	waitAudioState(t, client, AudioOn, 3*time.Second)
	host.mu.Lock()
	hs := host.sess
	host.mu.Unlock()
	if k := hs.audioKbps.Load(); k != audio.KbpsRelay {
		t.Fatalf("relay kbps %d", k)
	}
	if st := client.AudioStatus(); st.Kbps != audio.KbpsRelay {
		t.Fatalf("viewer sees %d kbps", st.Kbps)
	}
}
