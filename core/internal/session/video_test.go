package session

import (
	"bytes"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestCodecCapsRoundTrip(t *testing.T) {
	caps, pref, err := decodeCodecCaps(encodeCodecCaps(CodecCapH264|CodecCapH265, CodecH265))
	if err != nil || caps != CodecCapH264|CodecCapH265 || pref != CodecH265 {
		t.Fatalf("caps=%b pref=%d err=%v", caps, pref, err)
	}
	// Unknown bits are dropped, a missing preference means H.264.
	caps, pref, err = decodeCodecCaps([]byte{0xff})
	if err != nil || caps != codecCapAll || pref != CodecH264 {
		t.Fatalf("caps=%b pref=%d err=%v", caps, pref, err)
	}
	if _, _, err := decodeCodecCaps(nil); err == nil {
		t.Fatal("empty payload accepted")
	}
}

func TestVideoFrameRoundTrip(t *testing.T) {
	in := VideoFrame{Codec: CodecH265, Key: true, Width: 1920, Height: 1080, Data: []byte{0, 0, 0, 1, 0x40, 1, 2}}
	out, err := decodeVideo(encodeVideo(in))
	if err != nil {
		t.Fatal(err)
	}
	if out.Codec != in.Codec || out.Key != in.Key || out.Width != in.Width || out.Height != in.Height || !bytes.Equal(out.Data, in.Data) {
		t.Fatalf("got %+v", out)
	}
	in.Key = false
	in.Codec = CodecH264
	out, _ = decodeVideo(encodeVideo(in))
	if out.Key || out.Codec != CodecH264 {
		t.Fatalf("got %+v", out)
	}
	bad := [][]byte{
		nil,
		encodeVideo(VideoFrame{Codec: CodecH264, Width: 10, Height: 10}),                 // no data
		encodeVideo(VideoFrame{Codec: 9, Width: 10, Height: 10, Data: []byte{1}}),        // unknown codec
		encodeVideo(VideoFrame{Codec: CodecH264, Width: 0, Height: 10, Data: []byte{1}}), // bad size
	}
	for i, p := range bad {
		if _, err := decodeVideo(p); err == nil {
			t.Fatalf("case %d accepted", i)
		}
	}
}

func TestCodecInfoRoundTrip(t *testing.T) {
	in := CodecInfo{Codec: CodecH264, Hardware: true, Name: "NVIDIA H.264 Encoder MFT"}
	out, err := decodeCodecInfo(encodeCodecInfo(in))
	if err != nil || out != in {
		t.Fatalf("got %+v err=%v", out, err)
	}
	long := CodecInfo{Codec: CodecH265, Name: string(bytes.Repeat([]byte("x"), 500))}
	out, err = decodeCodecInfo(encodeCodecInfo(long))
	if err != nil || len(out.Name) != maxCodecName {
		t.Fatalf("name len %d err=%v", len(out.Name), err)
	}
}

func TestParseCodecPref(t *testing.T) {
	cases := []struct {
		in   string
		mask uint8
		pref byte
	}{
		{"", codecCapAll, CodecH264},
		{"auto", codecCapAll, CodecH264},
		{"H264", CodecCapH264, CodecH264},
		{"hevc", codecCapAll, CodecH265},
		{"h265", codecCapAll, CodecH265},
		{"jpeg", 0, CodecJPEG},
		{"bogus", codecCapAll, CodecH264},
	}
	for _, c := range cases {
		mask, pref := ParseCodecPref(c.in)
		if mask != c.mask || pref != c.pref {
			t.Errorf("%q: mask=%b pref=%d", c.in, mask, pref)
		}
	}
}

func TestChooseCodec(t *testing.T) {
	both := CodecCapH264 | CodecCapH265
	cases := []struct {
		vCaps uint8
		vPref byte
		hCaps uint8
		hPref byte
		want  byte
	}{
		{both, CodecH264, both, CodecH264, CodecH264},         // auto on both sides
		{both, CodecH265, both, CodecH264, CodecH265},         // viewer asks for H.265
		{both, CodecH264, both, CodecH265, CodecH265},         // host asks for H.265
		{CodecCapH264, CodecH265, both, CodecH265, CodecH264}, // viewer cannot decode H.265
		{both, CodecH265, CodecCapH264, CodecH264, CodecH264}, // host cannot encode H.265
		{CodecCapH265, CodecH264, both, CodecH264, CodecH265}, // only H.265 in common
		{0, CodecJPEG, both, CodecH264, CodecJPEG},
		{both, CodecH264, 0, CodecJPEG, CodecJPEG},
	}
	for i, c := range cases {
		if got := chooseCodec(c.vCaps, c.vPref, c.hCaps, c.hPref); got != c.want {
			t.Errorf("case %d: got %d want %d", i, got, c.want)
		}
	}
}

func TestVideoBitrateMapping(t *testing.T) {
	// Table points are exact.
	if got := videoBitrateKbps(1920, 1080, 1, 1); got != 4146 {
		t.Fatalf("1080p balanced = %d", got)
	}
	if got := videoBitrateKbps(3840, 2160, 1, 1); got != 10000 {
		t.Fatalf("4K balanced = %d", got)
	}
	// Quality presets scale the base.
	if lo, hi := videoBitrateKbps(1920, 1080, 0, 1), videoBitrateKbps(1920, 1080, 2, 1); lo != 2073 || hi != 6219 {
		t.Fatalf("presets lo=%d hi=%d", lo, hi)
	}
	// Interpolation is monotonic between table points.
	prev := 0
	for _, s := range [][2]int{{640, 480}, {800, 600}, {1024, 768}, {1280, 720}, {1280, 800}, {1600, 900}, {1920, 1080}, {1920, 1200}, {2560, 1440}, {3840, 2160}} {
		k := videoBitrateKbps(s[0], s[1], 1, 1)
		if k < prev {
			t.Fatalf("%dx%d: %d < %d", s[0], s[1], k, prev)
		}
		prev = k
	}
	// The QoS ratio scales the bitrate, with a floor.
	if got := videoBitrateKbps(1920, 1080, 1, 0.5); got != 2073 {
		t.Fatalf("ratio 0.5 = %d", got)
	}
	if got := videoBitrateKbps(1920, 1080, 0, 0.1); got != videoMinKbps {
		t.Fatalf("floor = %d", got)
	}
	if got := videoBitrateKbps(320, 240, 1, 1); got != videoMinKbps {
		t.Fatalf("tiny = %d", got)
	}
}

func TestQoSVideoEffective(t *testing.T) {
	q := newQoS()
	// Disabled until an acknowledgement arrives: the viewer's settings apply.
	if w, r, fps := q.videoEffective(0, 30, 1920, 1); w != 0 || r != 1 || fps != 30 {
		t.Fatalf("disabled: w=%d r=%v fps=%d", w, r, fps)
	}
	q.enabled = true
	q.ratio = 0.5
	q.fps = 12
	if w, r, fps := q.videoEffective(0, 30, 1920, 1); w != 0 || r != 0.5 || fps != 12 {
		t.Fatalf("ratio 0.5: w=%d r=%v fps=%d", w, r, fps)
	}
	// Only far below does the picture shrink, never under the floor.
	q.ratio = 0.2
	if w, _, _ := q.videoEffective(0, 30, 1920, 1); w != 1440 {
		t.Fatalf("ratio 0.2: w=%d", w)
	}
	q.ratio = 0.15
	if w, _, _ := q.videoEffective(1280, 30, 1920, 1); w != videoWidthFloor {
		t.Fatalf("ratio 0.15: w=%d", w)
	}
}

// fakeVideo is a VideoEncoderFactory and VideoDecoderFactory whose "codec"
// ships raw BGRA pixels, so the session logic can be tested without Media
// Foundation.
type fakeVideo struct {
	encCaps, decCaps uint8
	failEncoder      bool
	rfi              bool // encoders support reference frame invalidation
	invalidated      int

	mu        sync.Mutex
	encoders  int
	keys      int
	bitrates  []int
	lastCodec byte
}

func (f *fakeVideo) EncoderCaps() uint8 { return f.encCaps }
func (f *fakeVideo) DecoderCaps() uint8 { return f.decCaps }

func (f *fakeVideo) NewEncoder(codec byte, w, h, fps, kbps int, allowHW bool) (VideoEncoder, error) {
	if f.failEncoder {
		return nil, errors.New("no encoder")
	}
	f.mu.Lock()
	f.encoders++
	f.lastCodec = codec
	f.mu.Unlock()
	return &fakeEncoder{f: f, first: true}, nil
}

func (f *fakeVideo) NewDecoder(codec byte, w, h int) (VideoDecoder, error) {
	return &fakeDecoder{}, nil
}

type fakeEncoder struct {
	f     *fakeVideo
	first bool
	last  []byte
	seq   int64
}

func (e *fakeEncoder) CanInvalidate() bool { return e.f.rfi }
func (e *fakeEncoder) LastSeq() int64      { return e.seq }
func (e *fakeEncoder) InvalidateFrom(seq int64) bool {
	if !e.f.rfi || seq > e.seq {
		return false
	}
	e.f.mu.Lock()
	e.f.invalidated++
	e.f.mu.Unlock()
	return true
}

func (e *fakeEncoder) Encode(img *Image, forceKey bool) ([]byte, bool, error) {
	if img != nil {
		e.last = make([]byte, img.Width*img.Height*4)
		for y := 0; y < img.Height; y++ {
			copy(e.last[y*img.Width*4:(y+1)*img.Width*4], img.BGRA[y*img.Stride:])
		}
	}
	key := forceKey || e.first
	e.first = false
	e.seq++
	if key {
		e.f.mu.Lock()
		e.f.keys++
		e.f.mu.Unlock()
	}
	return append([]byte(nil), e.last...), key, nil
}

func (e *fakeEncoder) SetBitrate(kbps int) error {
	e.f.mu.Lock()
	e.f.bitrates = append(e.f.bitrates, kbps)
	e.f.mu.Unlock()
	return nil
}
func (e *fakeEncoder) Name() string   { return "fake" }
func (e *fakeEncoder) Hardware() bool { return false }
func (e *fakeEncoder) Close()         {}

type fakeDecoder struct{}

func (d *fakeDecoder) Decode(data []byte, dst *Bitmap) (bool, error) {
	if len(data) != dst.Width*dst.Height*4 {
		return false, errors.New("size mismatch")
	}
	copy(dst.BGRA, data)
	return true, nil
}
func (d *fakeDecoder) Name() string        { return "fake" }
func (d *fakeDecoder) ToleratesGaps() bool { return true }
func (d *fakeDecoder) Hardware() bool      { return false }
func (d *fakeDecoder) Close()              {}

type videoRun struct {
	host   *Host
	client *Client
	frames chan frameSnap
	logs   chan string
}

func startVideoSession(t *testing.T, src *fakeSource, hostVideo, viewerVideo *fakeVideo, hostCodec, viewerCodec string) *videoRun {
	t.Helper()
	logs := make(chan string, 256)
	logf := func(format string, args ...interface{}) {
		t.Logf(format, args...)
		select {
		case logs <- format:
		default:
		}
	}
	opts := HostOptions{Password: "pw-123456", Logf: logf, Codec: hostCodec}
	if hostVideo != nil {
		opts.Video = hostVideo
	}
	host := NewHost(src, &fakeSink{}, opts)
	if err := host.Start("127.0.0.1:0"); err != nil {
		t.Fatalf("host start: %v", err)
	}
	frames := make(chan frameSnap, 64)
	copts := ClientOptions{
		OnFrame: func(b *Bitmap, dirty []DirtyRect) {
			s := frameSnap{w: b.Width, h: b.Height, full: dirty == nil}
			i := (10*b.Width + 10) * 4
			copy(s.px[:], b.BGRA[i:i+4])
			select {
			case frames <- s:
			default:
			}
		},
		Logf:  logf,
		Codec: viewerCodec,
	}
	if viewerVideo != nil {
		copts.Video = viewerVideo
	}
	client, err := Dial(host.Addr(), "pw-123456", copts)
	if err != nil {
		host.Stop()
		t.Fatalf("dial: %v", err)
	}
	client.Start()
	t.Cleanup(func() {
		client.Close()
		host.Stop()
	})
	return &videoRun{host: host, client: client, frames: frames, logs: logs}
}

func paintCorner(src *fakeSource, v byte) {
	src.mu.Lock()
	img := cloneImage(src.img)
	src.mu.Unlock()
	for y := 0; y < 20; y++ {
		for x := 0; x < 20; x++ {
			p := img.BGRA[y*img.Stride+x*4:]
			p[0], p[1], p[2] = v, v, v
		}
	}
	src.SetImage(img)
}

// waitPixel waits for a frame whose probe pixel matches v.
func waitPixel(t *testing.T, r *videoRun, v byte) frameSnap {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case s := <-r.frames:
			if s.px[0] == v && s.px[1] == v && s.px[2] == v {
				return s
			}
		case <-deadline:
			t.Fatalf("timeout waiting for pixel %d", v)
		}
	}
}

func TestVideoSessionH264(t *testing.T) {
	src := &fakeSource{img: testImage(320, 240)}
	hv := &fakeVideo{encCaps: CodecCapH264 | CodecCapH265}
	vv := &fakeVideo{decCaps: CodecCapH264 | CodecCapH265}
	r := startVideoSession(t, src, hv, vv, "auto", "auto")

	// Wait until the host runs an encoder, then change the picture: it has
	// to arrive as a full video frame.
	deadline := time.Now().Add(5 * time.Second)
	for {
		hv.mu.Lock()
		n := hv.encoders
		hv.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("host never created an encoder")
		}
		paintCorner(src, 1)
		time.Sleep(50 * time.Millisecond)
	}
	paintCorner(src, 7)
	s := waitPixel(t, r, 7)
	if !s.full || s.w != 320 || s.h != 240 {
		t.Fatalf("video frame %+v", s)
	}
	hv.mu.Lock()
	codec := hv.lastCodec
	hv.mu.Unlock()
	if codec != CodecH264 {
		t.Fatalf("auto negotiated codec %d, want H.264", codec)
	}

	// A keyframe request from the viewer is honoured even on a static screen.
	hv.mu.Lock()
	keys := hv.keys
	hv.mu.Unlock()
	r.client.RequestKey()
	deadline = time.Now().Add(3 * time.Second)
	for {
		hv.mu.Lock()
		k := hv.keys
		hv.mu.Unlock()
		if k > keys {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("keyframe request ignored")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// MsgVideo is acknowledged like MsgFrame, so the pacing window works.
	r.host.mu.Lock()
	hs := r.host.sess
	r.host.mu.Unlock()
	if hs == nil || !hs.ackSeen.Load() || hs.framesAcked.Load() == 0 {
		t.Fatal("video frames were not acknowledged")
	}
}

func TestVideoSessionPrefersH265WhenAsked(t *testing.T) {
	src := &fakeSource{img: testImage(160, 120)}
	hv := &fakeVideo{encCaps: CodecCapH264 | CodecCapH265}
	vv := &fakeVideo{decCaps: CodecCapH264 | CodecCapH265}
	r := startVideoSession(t, src, hv, vv, "auto", "h265")
	for i := byte(1); i < 60; i++ {
		paintCorner(src, i)
		time.Sleep(30 * time.Millisecond)
		hv.mu.Lock()
		c := hv.lastCodec
		hv.mu.Unlock()
		if c == CodecH265 {
			waitPixel(t, r, i)
			return
		}
	}
	t.Fatal("H.265 was not negotiated")
}

func TestVideoFallsBackToJPEG(t *testing.T) {
	cases := []struct {
		name   string
		host   *fakeVideo
		viewer *fakeVideo
		hc, vc string
	}{
		{"old host", nil, &fakeVideo{decCaps: CodecCapH264}, "auto", "auto"},
		{"old viewer", &fakeVideo{encCaps: CodecCapH264}, nil, "auto", "auto"},
		{"viewer jpeg", &fakeVideo{encCaps: CodecCapH264}, &fakeVideo{decCaps: CodecCapH264}, "auto", "jpeg"},
		{"host jpeg", &fakeVideo{encCaps: CodecCapH264}, &fakeVideo{decCaps: CodecCapH264}, "jpeg", "auto"},
		{"no common codec", &fakeVideo{encCaps: CodecCapH265}, &fakeVideo{decCaps: CodecCapH264}, "auto", "auto"},
		{"encoder fails", &fakeVideo{encCaps: CodecCapH264, failEncoder: true}, &fakeVideo{decCaps: CodecCapH264}, "auto", "auto"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src := &fakeSource{img: testImage(160, 120)}
			r := startVideoSession(t, src, c.host, c.viewer, c.hc, c.vc)
			// JPEG tiles keep arriving (dirty != nil) after negotiation settled.
			time.Sleep(200 * time.Millisecond)
			for i := byte(10); i < 200; i += 10 {
				paintCorner(src, i)
				select {
				case s := <-r.frames:
					if !s.full {
						return
					}
				case <-time.After(time.Second):
				}
			}
			t.Fatal("no incremental JPEG update arrived")
		})
	}
}
