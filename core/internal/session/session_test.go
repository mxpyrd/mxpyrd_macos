package session

import (
	"encoding/hex"
	"errors"
	"net"
	"sync"
	"testing"
	"time"
)

func TestPBKDF2SHA256Vector(t *testing.T) {
	// RFC 7914 / common PBKDF2-HMAC-SHA256 test vector.
	got := pbkdf2SHA256([]byte("password"), []byte("salt"), 1, 32)
	want, _ := hex.DecodeString("120fb6cffcf8b32c43e7225256c4f837a86548c92ccc35480805987cb70be17b")
	if hex.EncodeToString(got) != hex.EncodeToString(want) {
		t.Fatalf("pbkdf2 mismatch: got %x want %x", got, want)
	}

	got = pbkdf2SHA256([]byte("password"), []byte("salt"), 4096, 32)
	want, _ = hex.DecodeString("c5e478d59288c841aa530db6845c4c8d962893a001ce4e11a4963873aa98134a")
	if hex.EncodeToString(got) != hex.EncodeToString(want) {
		t.Fatalf("pbkdf2 mismatch: got %x want %x", got, want)
	}
}

func TestHandshakeSuccess(t *testing.T) {
	cliRaw, srvRaw := net.Pipe()

	srvErr := make(chan error, 1)
	go func() {
		conn, err := ServerHandshake(srvRaw, "secret-123", false)
		if err != nil {
			srvErr <- err
			return
		}
		defer conn.Close()
		typ, payload, err := conn.ReadMsg()
		if err != nil {
			srvErr <- err
			return
		}
		if typ != MsgKey {
			srvErr <- errors.New("unexpected message type")
			return
		}
		srvErr <- conn.WriteMsg(MsgPong, payload)
	}()

	conn, err := ClientHandshake(cliRaw, "secret-123")
	if err != nil {
		t.Fatalf("client handshake: %v", err)
	}
	defer conn.Close()

	if err := conn.WriteMsg(MsgKey, []byte("hello")); err != nil {
		t.Fatalf("write: %v", err)
	}
	typ, payload, err := conn.ReadMsg()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if typ != MsgPong || string(payload) != "hello" {
		t.Fatalf("unexpected reply: %v %q", typ, payload)
	}
	if err := <-srvErr; err != nil {
		t.Fatalf("server: %v", err)
	}
}

func TestHandshakeWrongPassword(t *testing.T) {
	cliRaw, srvRaw := net.Pipe()

	go func() {
		_, err := ServerHandshake(srvRaw, "right-password", false)
		if !errors.Is(err, ErrBadPassword) {
			t.Errorf("server: got %v, want ErrBadPassword", err)
		}
	}()

	_, err := ClientHandshake(cliRaw, "wrong-password")
	if !errors.Is(err, ErrBadPassword) {
		t.Fatalf("client: got %v, want ErrBadPassword", err)
	}
}

func TestHandshakeBusy(t *testing.T) {
	cliRaw, srvRaw := net.Pipe()

	go func() {
		_, err := ServerHandshake(srvRaw, "pw123456", true)
		if !errors.Is(err, ErrBusy) {
			t.Errorf("server: got %v, want ErrBusy", err)
		}
	}()

	_, err := ClientHandshake(cliRaw, "pw123456")
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("client: got %v, want ErrBusy", err)
	}
}

func TestFrameCodecRoundTrip(t *testing.T) {
	img := testImage(80, 60)
	var enc encoder
	data, err := enc.encode(img, 70)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	var dec decoder
	bmp, err := dec.decode(data)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if bmp.Width != 80 || bmp.Height != 60 {
		t.Fatalf("decoded size %dx%d, want 80x60", bmp.Width, bmp.Height)
	}
	if len(bmp.BGRA) != 80*60*4 {
		t.Fatalf("decoded buffer length %d", len(bmp.BGRA))
	}

	// The top left pixel of the test pattern is pure red.
	if bmp.BGRA[0] > 20 || bmp.BGRA[1] > 20 || bmp.BGRA[2] < 235 {
		t.Fatalf("unexpected pixel B=%d G=%d R=%d", bmp.BGRA[0], bmp.BGRA[1], bmp.BGRA[2])
	}
}

func TestScaledSize(t *testing.T) {
	cases := []struct{ w, h, max, nw, nh int }{
		{1920, 1080, 0, 1920, 1080},
		{1920, 1080, 1366, 1366, 768},
		{1024, 768, 1366, 1024, 768},
		{1920, 1200, 1024, 1024, 640},
	}
	for _, c := range cases {
		nw, nh := scaledSize(c.w, c.h, c.max)
		if nw != c.nw || nh != c.nh {
			t.Errorf("scaledSize(%d,%d,%d) = %d,%d want %d,%d", c.w, c.h, c.max, nw, nh, c.nw, c.nh)
		}
	}
}

func TestFramePayloadCodec(t *testing.T) {
	img := testImage(200, 150)
	var enc encoder
	jpegData, err := enc.encode(img, 70)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	full := encodeFullFrame(200, 150, jpegData)
	f, err := decodeFrame(full)
	if err != nil {
		t.Fatalf("decode full: %v", err)
	}
	if !f.Full || f.Width != 200 || f.Height != 150 || len(f.JPEG) == 0 {
		t.Fatalf("unexpected full frame: %+v", f)
	}

	var te tileEncoder
	tileData, err := te.encode(img, tileRect{X: 64, Y: 64, W: 64, H: 64}, 70)
	if err != nil {
		t.Fatalf("tile encode: %v", err)
	}
	payload := encodeTileFrame(200, 150, []Tile{{
		X: 64, Y: 64, W: 64, H: 64,
		JPEG: append([]byte(nil), tileData...),
	}})
	f, err = decodeFrame(payload)
	if err != nil {
		t.Fatalf("decode tiles: %v", err)
	}
	if f.Full || len(f.Tiles) != 1 || f.Tiles[0].X != 64 || f.Tiles[0].Y != 64 {
		t.Fatalf("unexpected tile frame: %+v", f)
	}

	if _, err := decodeFrame(full[:6]); err == nil {
		t.Fatal("truncated full frame was accepted")
	}
	truncated := append([]byte(nil), payload[:len(payload)-1]...)
	if _, err := decodeFrame(truncated); err == nil {
		t.Fatal("truncated tile frame was accepted")
	}
}

func TestDifferTiles(t *testing.T) {
	img := testImage(200, 150)
	var d differ
	if !d.sizeChanged(img) {
		t.Fatal("new differ should request a full frame")
	}
	d.commitAll(img)
	if rects := d.changedTiles(img); len(rects) != 0 {
		t.Fatalf("unchanged frame produced %d tiles", len(rects))
	}

	img2 := cloneImage(img)
	p := img2.BGRA[149*img2.Stride+199*4:]
	p[0], p[1], p[2] = 1, 2, 3

	rects := d.changedTiles(img2)
	if len(rects) != 1 {
		t.Fatalf("got %d changed tiles, want 1", len(rects))
	}
	if r := rects[0]; r.X != 192 || r.Y != 128 || r.W != 8 || r.H != 22 {
		t.Fatalf("unexpected tile rect %+v", r)
	}

	d.commit(img2, rects)
	if rects := d.changedTiles(img2); len(rects) != 0 {
		t.Fatalf("commit did not update the previous frame: %d tiles", len(rects))
	}
}

func cloneImage(src *Image) *Image {
	dst := &Image{
		Width:  src.Width,
		Height: src.Height,
		Stride: src.Width * 4,
		BGRA:   make([]byte, src.Width*src.Height*4),
	}
	for y := 0; y < src.Height; y++ {
		copy(dst.BGRA[y*dst.Stride:(y+1)*dst.Stride], src.BGRA[y*src.Stride:y*src.Stride+src.Width*4])
	}
	return dst
}

// fakeSource returns a synthetic desktop that tests can replace.
type fakeSource struct {
	mu       sync.Mutex
	img      *Image
	monitors []Monitor
	maxWidth int
}

func (f *fakeSource) Capture(maxWidth, monitor int) (*Image, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.maxWidth = maxWidth
	return f.img, nil
}

func (f *fakeSource) lastMaxWidth() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.maxWidth
}

func (f *fakeSource) Cursor() Cursor {
	return Cursor{Visible: false, Shape: CursorHidden}
}

func (f *fakeSource) Size() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.img.Width, f.img.Height
}

func (f *fakeSource) Monitors() []Monitor {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.monitors) > 0 {
		return f.monitors
	}
	return []Monitor{{
		X: 0, Y: 0,
		Width: f.img.Width, Height: f.img.Height,
		Primary: true,
	}}
}

func (f *fakeSource) SetImage(img *Image) {
	f.mu.Lock()
	f.img = img
	f.mu.Unlock()
}

// fakeSink records what the host would have injected.
type fakeSink struct {
	mu       sync.Mutex
	moves    []MouseEvent
	buttons  []string
	keys     []KeyEvent
	released bool
}

func (f *fakeSink) MouseMove(nx, ny int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.moves = append(f.moves, MouseEvent{Kind: MouseMove, NX: uint16(nx), NY: uint16(ny)})
}

func (f *fakeSink) MouseButton(button int, down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	state := "up"
	if down {
		state = "down"
	}
	f.buttons = append(f.buttons, state)
}

func (f *fakeSink) MouseWheel(delta int) {}

func (f *fakeSink) Key(vk, scan uint16, extended, down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys = append(f.keys, KeyEvent{VK: vk, Scan: scan, Extended: extended, Down: down})
}

func (f *fakeSink) ReleaseAll() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.released = true
}

func (f *fakeSink) countMoves() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.moves)
}

func (f *fakeSink) countKeys() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.keys)
}

func (f *fakeSink) countButtons() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.buttons)
}

func (f *fakeSink) lastMove() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.moves) == 0 {
		return -1, -1
	}
	m := f.moves[len(f.moves)-1]
	return int(m.NX), int(m.NY)
}

func TestAggregateRects(t *testing.T) {
	// A 3x3 grid of 64px tiles changes in a 2x2 block -> collapses to one rect.
	tiles := []tileRect{
		{X: 0, Y: 0, W: 64, H: 64}, {X: 64, Y: 0, W: 64, H: 64},
		{X: 0, Y: 64, W: 64, H: 64}, {X: 64, Y: 64, W: 64, H: 64},
	}
	agg := aggregateRects(tiles, 192, 192)
	if len(agg) != 1 {
		t.Fatalf("expected 1 aggregated rect, got %d: %+v", len(agg), agg)
	}
	if agg[0].X != 0 || agg[0].Y != 0 || agg[0].W != 128 || agg[0].H != 128 {
		t.Fatalf("unexpected aggregate: %+v", agg[0])
	}

	// Two separated blocks stay separate.
	tiles2 := []tileRect{
		{X: 0, Y: 0, W: 64, H: 64},
		{X: 128, Y: 128, W: 64, H: 64},
	}
	agg2 := aggregateRects(tiles2, 320, 320)
	if len(agg2) != 2 {
		t.Fatalf("expected 2 rects, got %d: %+v", len(agg2), agg2)
	}

	// A horizontal run crossing the right boundary clamps the merged width to
	// the image edge: three contiguous 64px tiles (x=0,64,128) in a 224px-wide
	// image merge into one rect clamped to 192px.
	tiles3 := []tileRect{
		{X: 0, Y: 0, W: 64, H: 64},
		{X: 64, Y: 0, W: 64, H: 64},
		{X: 128, Y: 0, W: 64, H: 64},
	}
	agg3 := aggregateRects(tiles3, 224, 224)
	if len(agg3) != 1 {
		t.Fatalf("expected 1 merged rect, got %d: %+v", len(agg3), agg3)
	}
	if agg3[0].W != 192 {
		t.Fatalf("expected width clamped to 192, got %d", agg3[0].W)
	}

	// A single tile is returned unchanged (already clamped by the differ).
	agg4 := aggregateRects([]tileRect{{X: 192, Y: 0, W: 64, H: 64}}, 224, 224)
	if len(agg4) != 1 || agg4[0].W != 64 {
		t.Fatalf("single tile should be unchanged: %+v", agg4)
	}
}

func TestStreamSettingsCodec(t *testing.T) {
	want := StreamSettings{MaxWidth: 2560, Quality: 95, FPS: 60}
	got, err := decodeStreamSettings(encodeStreamSettings(want))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got != want {
		t.Fatalf("got %+v want %+v", got, want)
	}
}

func TestHostAppliesStreamSettings(t *testing.T) {
	src := &fakeSource{img: testImage(128, 64)}
	host := NewHost(src, &fakeSink{}, HostOptions{Password: "pw-123456"})
	if err := host.Start("127.0.0.1:0"); err != nil {
		t.Fatalf("host start: %v", err)
	}
	defer host.Stop()

	client, err := Dial(host.Addr(), "pw-123456", ClientOptions{})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	client.Start()
	client.SendStreamSettings(StreamSettings{MaxWidth: 1280, Quality: 70, FPS: 30})

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if src.lastMaxWidth() == 1280 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("host did not apply max width, last=%d", src.lastMaxWidth())
}

func TestScreenInfoCodec(t *testing.T) {
	info := ScreenInfo{
		Width:  3840,
		Height: 1080,
		Monitors: []Monitor{
			{X: 0, Y: 0, Width: 1920, Height: 1080, Primary: true},
			{X: 1920, Y: 0, Width: 1920, Height: 1080},
		},
	}
	payload := encodeScreenInfo(info)
	got, err := decodeScreenInfo(payload)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Width != 3840 || got.Height != 1080 || len(got.Monitors) != 2 {
		t.Fatalf("unexpected screen info: %+v", got)
	}
	if got.Monitors[0].X != 0 || !got.Monitors[0].Primary {
		t.Fatalf("first monitor: %+v", got.Monitors[0])
	}
	if got.Monitors[1].X != 1920 || got.Monitors[1].Width != 1920 {
		t.Fatalf("second monitor: %+v", got.Monitors[1])
	}
}

func TestMoveMouseOnSecondMonitor(t *testing.T) {
	sink := &fakeSink{}
	h := &Host{sink: sink}
	hs := &hostSession{}
	hs.setVirtualRect(0, 0, 3840, 1080)
	hs.setCaptureRect(1920, 0, 1920, 1080)

	// Center of the second monitor maps to the normalized center of the
	// virtual desktop.
	h.moveMouse(hs, 32767, 32767)
	nx, ny := sink.lastMove()
	if nx < 48000 || nx > 50000 || ny < 32000 || ny > 33500 {
		t.Fatalf("mapped to %d,%d, expected roughly the middle of the right half", nx, ny)
	}

	// Top-left of the second monitor maps to the middle of the virtual width.
	h.moveMouse(hs, 0, 0)
	nx, ny = sink.lastMove()
	if nx < 32000 || nx > 33500 || ny != 0 {
		t.Fatalf("mapped to %d,%d want about 32767,0", nx, ny)
	}
}

func TestClientReceivesMonitorList(t *testing.T) {
	src := &fakeSource{img: testImage(128, 64)}
	src.monitors = []Monitor{
		{X: 0, Y: 0, Width: 64, Height: 64, Primary: true},
		{X: 64, Y: 0, Width: 64, Height: 64},
	}

	host := NewHost(src, &fakeSink{}, HostOptions{Password: "pw-123456", AllowControl: true})
	if err := host.Start("127.0.0.1:0"); err != nil {
		t.Fatalf("host start: %v", err)
	}
	defer host.Stop()

	infos := make(chan ScreenInfo, 1)
	client, err := Dial(host.Addr(), "pw-123456", ClientOptions{
		OnScreenInfo: func(info ScreenInfo) {
			select {
			case infos <- info:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	client.Start()

	select {
	case info := <-infos:
		if len(info.Monitors) != 2 {
			t.Fatalf("got %d monitors", len(info.Monitors))
		}
		if info.Monitors[1].X != 64 {
			t.Fatalf("second monitor x = %d", info.Monitors[1].X)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for screen info")
	}
}

type frameSnap struct {
	w, h int
	px   [4]byte
	full bool
}

func TestHostClientSession(t *testing.T) {
	src := &fakeSource{img: testImage(320, 240)}
	sink := &fakeSink{}
	host := NewHost(src, sink, HostOptions{
		Password:     "pw-123456",
		AllowControl: true,
		Logf:         t.Logf,
	})
	if err := host.Start("127.0.0.1:0"); err != nil {
		t.Fatalf("host start: %v", err)
	}
	defer host.Stop()

	frames := make(chan frameSnap, 8)
	closed := make(chan error, 1)
	client, err := Dial(host.Addr(), "pw-123456", ClientOptions{
		OnFrame: func(b *Bitmap, dirty []DirtyRect) {
			s := frameSnap{w: b.Width, h: b.Height, full: dirty == nil}
			if b.Width > 10 && b.Height > 10 {
				i := (10*b.Width + 10) * 4
				copy(s.px[:], b.BGRA[i:i+4])
			}
			select {
			case frames <- s:
			default:
			}
		},
		OnClose: func(err error) { closed <- err },
		Logf:    t.Logf,
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	client.Start()

	select {
	case s := <-frames:
		if s.w != 320 || s.h != 240 || !s.full {
			t.Fatalf("frame size %dx%d full=%v", s.w, s.h, s.full)
		}
	case err := <-closed:
		t.Fatalf("connection closed early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for the first frame")
	}

	client.SendMouseMove(65535, 0)
	client.SendMouseButton(int(ButtonLeft), true, 1000, 2000)
	client.SendKey(KeyEvent{Down: true, VK: 0x41, Scan: 0x1e})

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if sink.countMoves() > 0 && sink.countButtons() > 0 && sink.countKeys() > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if sink.countMoves() == 0 || sink.countButtons() == 0 || sink.countKeys() == 0 {
		t.Fatalf("input not delivered: moves=%d buttons=%d keys=%d",
			sink.countMoves(), sink.countButtons(), sink.countKeys())
	}

	// Changing a small region must produce an incremental tile update that the
	// viewer merges into its framebuffer.
	src.mu.Lock()
	base := src.img
	src.mu.Unlock()
	updated := cloneImage(base)
	for y := 0; y < 30; y++ {
		for x := 0; x < 30; x++ {
			p := updated.BGRA[y*updated.Stride+x*4:]
			p[0], p[1], p[2] = 0, 0, 0
		}
	}
	src.SetImage(updated)

	select {
	case s := <-frames:
		if s.full {
			t.Fatal("expected an incremental tile update, got a full frame")
		}
		if s.px[0] > 40 || s.px[1] > 40 || s.px[2] > 40 {
			t.Fatalf("tile update not applied: pixel B=%d G=%d R=%d", s.px[0], s.px[1], s.px[2])
		}
	case err := <-closed:
		t.Fatalf("connection closed while waiting for tile update: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for tile update")
	}
}

func TestHostIgnoresInputWhenViewOnly(t *testing.T) {
	src := &fakeSource{img: testImage(64, 64)}
	sink := &fakeSink{}
	host := NewHost(src, sink, HostOptions{Password: "pw-123456", AllowControl: false})
	if err := host.Start("127.0.0.1:0"); err != nil {
		t.Fatalf("host start: %v", err)
	}
	defer host.Stop()

	client, err := Dial(host.Addr(), "pw-123456", ClientOptions{})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	client.Start()

	time.Sleep(300 * time.Millisecond)
	client.SendMouseButton(int(ButtonLeft), true, 100, 100)
	client.SendKey(KeyEvent{Down: true, VK: 0x41, Scan: 0x1e})
	time.Sleep(400 * time.Millisecond)

	if sink.countButtons() != 0 || sink.countKeys() != 0 {
		t.Fatalf("view-only host accepted input: buttons=%d keys=%d", sink.countButtons(), sink.countKeys())
	}
}

func TestHostRejectsSecondClient(t *testing.T) {
	src := &fakeSource{img: testImage(64, 64)}
	sink := &fakeSink{}
	host := NewHost(src, sink, HostOptions{Password: "pw-123456", AllowControl: true})
	if err := host.Start("127.0.0.1:0"); err != nil {
		t.Fatalf("host start: %v", err)
	}
	defer host.Stop()

	first, err := Dial(host.Addr(), "pw-123456", ClientOptions{})
	if err != nil {
		t.Fatalf("first dial: %v", err)
	}
	defer first.Close()
	first.Start()

	time.Sleep(200 * time.Millisecond)

	_, err = Dial(host.Addr(), "pw-123456", ClientOptions{})
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("second dial: got %v, want ErrBusy", err)
	}
}

func testImage(w, h int) *Image {
	img := &Image{Width: w, Height: h, Stride: w * 4, BGRA: make([]byte, w*h*4)}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			p := img.BGRA[y*img.Stride+x*4:]
			p[0] = byte(x * 255 / maxInt(w-1, 1)) // B
			p[1] = byte(y * 255 / maxInt(h-1, 1)) // G
			p[2] = 255                            // R
			p[3] = 255                            // A
		}
	}
	return img
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
