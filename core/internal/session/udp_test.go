package session

import (
	"bytes"
	"math/rand"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testUDPPair(t *testing.T) (*udpCrypto, *udpCrypto) {
	t.Helper()
	master := bytes.Repeat([]byte{7}, 32)
	h, err := newUDPCrypto(master, true)
	if err != nil {
		t.Fatal(err)
	}
	c, err := newUDPCrypto(master, false)
	if err != nil {
		t.Fatal(err)
	}
	return h, c
}

type fakeClock struct{ t time.Time }

func (f *fakeClock) now() time.Time { return f.t }

func collect() (*[]udpEvent, func(udpEvent)) {
	var evs []udpEvent
	return &evs, func(e udpEvent) { evs = append(evs, e) }
}

func TestUDPCryptoRejectsForgery(t *testing.T) {
	h, c := testUDPPair(t)
	pkt := h.seal(nil, []byte{udpShard, 1, 2, 3})
	if _, err := c.open(append([]byte(nil), pkt...)); err != nil {
		t.Fatalf("open: %v", err)
	}
	bad := append([]byte(nil), pkt...)
	bad[len(bad)-1] ^= 1
	if _, err := c.open(bad); err == nil {
		t.Fatal("tampered packet accepted")
	}
	// The viewer's own key cannot open what it sent itself.
	if _, err := c.open(c.seal(nil, []byte{udpHello})); err == nil {
		t.Fatal("wrong direction accepted")
	}
}

func TestUDPFramesSurviveLossWithinParity(t *testing.T) {
	h, c := testUDPPair(t)
	rng := rand.New(rand.NewSource(1))
	evs, emit := collect()
	r := newUDPReassembler(emit)
	clk := &fakeClock{t: time.Unix(100, 0)}
	r.nowFunc = clk.now
	sizes := []int{1, 900, 1100, 1101, 5000, 52800, 52801, 400000}
	var want [][]byte
	for i, n := range sizes {
		frame := make([]byte, n)
		rng.Read(frame)
		want = append(want, frame)
		pkts, _, err := buildShardPackets(h, uint32(i+1), frame, 200)
		if err != nil {
			t.Fatal(err)
		}
		// Drop up to the parity count of every block, shuffle the rest.
		var keep [][]byte
		perBlock := map[int][]int{}
		for j, p := range pkts {
			plain, err := c.open(append([]byte(nil), p...))
			if err != nil {
				t.Fatal(err)
			}
			hd, _, _ := parseShardHeader(plain)
			perBlock[int(hd.block)] = append(perBlock[int(hd.block)], j)
			_ = hd
		}
		drop := map[int]bool{}
		for _, idx := range perBlock {
			plain, _ := c.open(append([]byte(nil), pkts[idx[0]]...))
			hd, _, _ := parseShardHeader(plain)
			// Lose data shards (they come first), the case parity repairs.
			for k := 0; k < int(hd.parity) && k < len(idx); k++ {
				drop[idx[k]] = true
			}
		}
		for j, p := range pkts {
			if !drop[j] {
				keep = append(keep, p)
			}
		}
		rng.Shuffle(len(keep), func(a, b int) { keep[a], keep[b] = keep[b], keep[a] })
		for _, p := range keep {
			plain, err := c.open(append([]byte(nil), p...))
			if err != nil {
				t.Fatal(err)
			}
			r.addShard(plain)
		}
		clk.t = clk.t.Add(16 * time.Millisecond)
	}
	if len(*evs) != len(sizes) {
		t.Fatalf("got %d frames, want %d", len(*evs), len(sizes))
	}
	for i, e := range *evs {
		if e.id != uint32(i+1) || !bytes.Equal(e.payload, want[i]) {
			t.Fatalf("frame %d mismatch (id %d, %d bytes)", i+1, e.id, len(e.payload))
		}
		if e.gap != (i == 0) {
			t.Fatalf("frame %d gap=%v", i+1, e.gap)
		}
	}
	if s := r.snapshot(); s.Lost != 0 || s.Repaired == 0 {
		t.Fatalf("stats %+v", s)
	}
}

func feedFrame(t *testing.T, h, c *udpCrypto, r *udpReassembler, id uint32, frame []byte, permille int, skip func(i int) bool) {
	t.Helper()
	pkts, _, err := buildShardPackets(h, id, frame, permille)
	if err != nil {
		t.Fatal(err)
	}
	for i, p := range pkts {
		if skip != nil && skip(i) {
			continue
		}
		plain, err := c.open(append([]byte(nil), p...))
		if err != nil {
			t.Fatal(err)
		}
		r.addShard(plain)
	}
}

func TestUDPLostFrameIsSkipped(t *testing.T) {
	h, c := testUDPPair(t)
	evs, emit := collect()
	r := newUDPReassembler(emit)
	clk := &fakeClock{t: time.Unix(100, 0)}
	r.nowFunc = clk.now
	frame := bytes.Repeat([]byte{1}, 3000)
	feedFrame(t, h, c, r, 1, frame, 0, nil)
	feedFrame(t, h, c, r, 2, frame, 0, nil)
	feedFrame(t, h, c, r, 3, frame, 0, func(i int) bool { return i == 1 }) // unrecoverable
	feedFrame(t, h, c, r, 4, frame, 0, nil)
	if len(*evs) != 2 {
		t.Fatalf("frame 4 delivered before frame 3 was given up: %d events", len(*evs))
	}
	clk.t = clk.t.Add(udpReorderWait)
	r.tick()
	feedFrame(t, h, c, r, 5, frame, 0, nil)
	got := *evs
	if len(got) != 4 || got[2].id != 4 || !got[2].gap || got[3].id != 5 || got[3].gap {
		t.Fatalf("events %+v", got)
	}
	if s := r.snapshot(); s.Lost != 1 || s.Delivered != 4 {
		t.Fatalf("stats %+v", s)
	}
}

func TestUDPTailLossNeedsAnnouncement(t *testing.T) {
	h, c := testUDPPair(t)
	evs, emit := collect()
	r := newUDPReassembler(emit)
	clk := &fakeClock{t: time.Unix(100, 0)}
	r.nowFunc = clk.now
	frame := bytes.Repeat([]byte{2}, 2000)
	feedFrame(t, h, c, r, 10, frame, 0, nil)
	// Frame 11 vanished completely; only MsgUDPSent tells the viewer.
	r.noteSent(11)
	clk.t = clk.t.Add(udpSentGrace)
	r.tick()
	got := *evs
	if len(got) != 2 || got[1].id != 11 || got[1].payload != nil || !got[1].gap {
		t.Fatalf("events %+v", got)
	}
}

func waitLog(t *testing.T, logs chan string, part string, d time.Duration) {
	t.Helper()
	deadline := time.After(d)
	for {
		select {
		case l := <-logs:
			if strings.Contains(l, part) {
				return
			}
		case <-deadline:
			t.Fatalf("timeout waiting for log %q", part)
		}
	}
}

func startUDPVideo(t *testing.T, drop func() bool, noUDP bool) (*videoRun, *fakeSource, *fakeVideo) {
	t.Helper()
	src := &fakeSource{img: testImage(320, 240)}
	hv := &fakeVideo{encCaps: CodecCapH264}
	vv := &fakeVideo{decCaps: CodecCapH264}
	hookUDP = func(h *Host) {
		h.testUDPDrop = drop
		h.opts.NoUDP = noUDP
	}
	t.Cleanup(func() { hookUDP = nil })
	r := startVideoSession(t, src, hv, vv, "auto", "auto")
	return r, src, hv
}

func TestVideoSessionOverUDP(t *testing.T) {
	r, src, _ := startUDPVideo(t, nil, false)
	waitLog(t, r.logs, "画面改走 UDP", 5*time.Second)
	for v := byte(10); v < 20; v++ {
		paintCorner(src, v)
		waitPixel(t, r, v)
	}
	r.host.mu.Lock()
	hs := r.host.sess
	r.host.mu.Unlock()
	u := hs.udpState()
	if u == nil || !u.isLive() || u.shardsSent.Load() == 0 {
		t.Fatal("video did not travel over UDP")
	}
	if int32(hs.framesSent.Load()-hs.framesAcked.Load()) > maxFramesInFlight {
		t.Fatalf("acks lag: sent %d acked %d", hs.framesSent.Load(), hs.framesAcked.Load())
	}
}

func TestVideoSessionUDPWithLoss(t *testing.T) {
	var mu sync.Mutex
	rng := rand.New(rand.NewSource(3))
	drop := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return rng.Intn(100) < 3
	}
	r, src, _ := startUDPVideo(t, drop, false)
	waitLog(t, r.logs, "画面改走 UDP", 5*time.Second)
	for v := byte(30); v < 45; v++ {
		paintCorner(src, v)
		waitPixel(t, r, v)
	}
}

func TestVideoSessionUDPBlackholeFallsBack(t *testing.T) {
	var blackhole sync.Map
	r, src, _ := startUDPVideo(t, func() bool { _, ok := blackhole.Load(1); return ok }, false)
	waitLog(t, r.logs, "画面改走 UDP", 5*time.Second)
	blackhole.Store(1, true)
	for v := byte(50); ; v++ {
		paintCorner(src, v)
		select {
		case l := <-r.logs:
			if strings.Contains(l, "画面改回原来的连接") {
				goto back
			}
		case <-time.After(100 * time.Millisecond):
		}
		if v > 150 {
			t.Fatal("host never gave up a dead UDP path")
		}
	}
back:
	paintCorner(src, 200)
	waitPixel(t, r, 200)
}

func TestVideoSessionNoUDP(t *testing.T) {
	r, src, _ := startUDPVideo(t, nil, true)
	paintCorner(src, 77)
	waitPixel(t, r, 77)
	r.host.mu.Lock()
	hs := r.host.sess
	r.host.mu.Unlock()
	if u := hs.udpState(); u != nil {
		t.Fatal("UDP used although the host disabled it")
	}
}

func TestRFIMessagesRoundTrip(t *testing.T) {
	if f := decodeUDPOffer(encodeUDPOffer(udpFlagRFI)); f != udpFlagRFI {
		t.Fatalf("offer flags %d", f)
	}
	if f := decodeUDPOffer([]byte{udpVersion}); f != 0 {
		t.Fatalf("old offer flags %d", f)
	}
	k, p, f, ok := decodeUDPAcceptFlags(encodeUDPAccept(udpKindLAN, 4321, udpFlagRFI))
	if !ok || k != udpKindLAN || p != 4321 || f != udpFlagRFI {
		t.Fatalf("accept %d %d %d %v", k, p, f, ok)
	}
	// An old viewer still reads a new host's accept.
	if k, p, ok := decodeUDPAccept(encodeUDPAccept(udpKindP2P, 0, udpFlagRFI)); !ok || k != udpKindP2P || p != 0 {
		t.Fatal("old decode of new accept")
	}
	if len(encodeUDPAccept(udpKindLAN, 1)) != 4 {
		t.Fatal("accept without flags must keep the old size")
	}
	a, b, ok := decodeRFI(encodeRFI(7, 9))
	if !ok || a != 7 || b != 9 {
		t.Fatal("rfi round trip")
	}
	v, err := decodeVideo(encodeVideo(VideoFrame{Codec: CodecH264, Width: 4, Height: 4, Data: []byte{1}, Recovery: true}))
	if err != nil || !v.Recovery || v.Key {
		t.Fatalf("recovery flag: %+v %v", v, err)
	}
}

// A whole frame lost on the UDP channel is recovered by invalidating it in
// the encoder, without a keyframe, when the encoder supports it; otherwise
// the old keyframe path still works.
func TestVideoSessionUDPRefFrameInvalidation(t *testing.T) {
	for _, rfi := range []bool{true, false} {
		t.Run(map[bool]string{true: "rfi", false: "keyframe"}[rfi], func(t *testing.T) {
			var dropping atomic.Bool
			src := &fakeSource{img: testImage(320, 240)}
			hv := &fakeVideo{encCaps: CodecCapH264, rfi: rfi}
			vv := &fakeVideo{decCaps: CodecCapH264}
			hookUDP = func(h *Host) { h.testUDPDrop = dropping.Load }
			t.Cleanup(func() { hookUDP = nil })
			r := startVideoSession(t, src, hv, vv, "auto", "auto")
			waitLog(t, r.logs, "画面改走 UDP", 5*time.Second)
			paintCorner(src, 60)
			waitPixel(t, r, 60)
			hv.mu.Lock()
			keysBefore := hv.keys
			hv.mu.Unlock()
			for round := 0; round < 3; round++ {
				dropping.Store(true)
				paintCorner(src, byte(70+round*10))
				time.Sleep(40 * time.Millisecond)
				dropping.Store(false)
				paintCorner(src, byte(75+round*10))
				waitPixel(t, r, byte(75+round*10))
				time.Sleep(300 * time.Millisecond)
			}
			hv.mu.Lock()
			keys, inval := hv.keys-keysBefore, hv.invalidated
			hv.mu.Unlock()
			if rfi {
				if inval == 0 || keys != 0 {
					t.Fatalf("rfi: invalidated %d, keyframes %d", inval, keys)
				}
			} else if keys == 0 || inval != 0 {
				t.Fatalf("no rfi: invalidated %d, keyframes %d", inval, keys)
			}
		})
	}
}
