package session

import (
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"mxpyrd/internal/dgram"
)

// Host side of video over UDP, see udpvideo.go.

const (
	udpStartPermille = 150 // parity shards per 1000 data shards
	udpMinPermille   = 50
	udpMaxPermille   = 500
	udpDeadAfter     = 4 * time.Second
	udpSentEvery     = 100 * time.Millisecond
	udpLossLogEvery  = 30 * time.Second
	// udpPaceBurst is how many bytes may leave back to back before pacing
	// kicks in; udpPaceMinBps the lowest pacing rate.
	udpPaceBurst  = 64 << 10
	udpPaceMinBps = 20_000_000 / 8
)

// lanUDP is the host's UDP socket on the listening port, shared by
// whichever session is active.
type lanUDP struct {
	c    *net.UDPConn
	port int
}

func openLanUDP(ln net.Listener) *lanUDP {
	ta, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		return nil
	}
	uc, err := net.ListenUDP("udp", &net.UDPAddr{IP: ta.IP, Port: ta.Port, Zone: ta.Zone})
	if err != nil {
		return nil
	}
	_ = uc.SetReadBuffer(1 << 20)
	_ = uc.SetWriteBuffer(4 << 20)
	return &lanUDP{c: uc, port: ta.Port}
}

// lanUDPLoop routes datagrams to the active session.
func (h *Host) lanUDPLoop(l *lanUDP) {
	buf := make([]byte, udpMaxPacket+64)
	for {
		n, addr, err := l.c.ReadFromUDP(buf)
		if err != nil {
			if h.isStopped() {
				return
			}
			time.Sleep(20 * time.Millisecond)
			continue
		}
		if !dgram.IsVideo(buf[:n]) {
			continue
		}
		h.mu.Lock()
		hs := h.sess
		h.mu.Unlock()
		if hs == nil {
			continue
		}
		u := hs.udpState()
		if u == nil || u.kind != udpKindLAN {
			continue
		}
		plain, err := hs.conn.udp.open(buf[:n])
		if err != nil {
			continue
		}
		u.onPacket(plain, addr)
	}
}

type hostUDP struct {
	h    *Host
	hs   *hostSession
	kind byte
	path dgram.Path // P2P
	lan  *lanUDP
	addr atomic.Pointer[net.UDPAddr]

	sendMu sync.Mutex
	live   bool // guarded by sendMu
	// liveA mirrors live for the sound sender, which must not wait behind
	// a paced video frame.
	liveA atomic.Bool

	permille   atomic.Int32
	kbps       atomic.Int32
	shardsSent atomic.Uint32
	lastID     atomic.Uint32
	lastRecv   atomic.Int64

	// Pacing, guarded by sendMu.
	tokens   float64
	tokensAt time.Time

	// testDrop, set by tests, drops outgoing shards.
	testDrop func() bool

	// Report bookkeeping, only touched by the read loop.
	prevStats   udpStats
	prevSent    uint32
	deadReports int
	lossReports int
	lossLogAt   time.Time
}

func (hs *hostSession) udpState() *hostUDP {
	hs.udpMu.Lock()
	defer hs.udpMu.Unlock()
	return hs.udp
}

// handleUDPOffer answers MsgUDPOffer.
func (h *Host) handleUDPOffer(hs *hostSession, payload []byte) {
	if h.opts.NoUDP || hs.udpState() != nil || hs.conn.udp == nil {
		_ = hs.conn.WriteMsg(MsgUDPAccept, encodeUDPAccept(udpKindNone, 0))
		return
	}
	u := &hostUDP{h: h, hs: hs, testDrop: h.testUDPDrop}
	u.permille.Store(udpStartPermille)
	if p := pathOf(hs.conn.raw); p != nil {
		u.kind, u.path = udpKindP2P, p
	} else if _, tcp := hs.conn.raw.(*net.TCPConn); tcp && h.lanUDP != nil {
		u.kind, u.lan = udpKindLAN, h.lanUDP
	} else {
		_ = hs.conn.WriteMsg(MsgUDPAccept, encodeUDPAccept(udpKindNone, 0))
		return
	}
	hs.udpMu.Lock()
	hs.udp = u
	hs.udpMu.Unlock()
	if u.kind == udpKindP2P {
		go u.p2pReadLoop()
	}
	port := 0
	if u.lan != nil {
		port = u.lan.port
	}
	var flags byte
	if decodeUDPOffer(payload)&udpFlagRFI != 0 && h.opts.Video != nil {
		flags |= udpFlagRFI
	}
	_ = hs.conn.WriteMsg(MsgUDPAccept, encodeUDPAccept(u.kind, port, flags))
}

func (u *hostUDP) p2pReadLoop() {
	buf := make([]byte, udpMaxPacket+64)
	for {
		n, err := u.path.ReadPacket(buf)
		if err != nil {
			return
		}
		select {
		case <-u.hs.stop:
			return
		default:
		}
		plain, err := u.hs.conn.udp.open(buf[:n])
		if err != nil {
			continue
		}
		u.onPacket(plain, nil)
	}
}

func (u *hostUDP) onPacket(plain []byte, from *net.UDPAddr) {
	switch plain[0] {
	case udpHello:
		if len(plain) < 9 {
			return
		}
		if from != nil {
			u.addr.Store(from)
		}
		u.lastRecv.Store(time.Now().UnixNano())
		ack := append([]byte{udpHelloAck}, plain[1:9]...)
		_ = u.write(u.hs.conn.udp.seal(nil, ack))
	case udpKeepalive:
		if from != nil {
			u.addr.Store(from) // follows a NAT rebinding
		}
		u.lastRecv.Store(time.Now().UnixNano())
	}
}

func (u *hostUDP) write(pkt []byte) error {
	if u.kind == udpKindP2P {
		return u.path.WritePacket(pkt)
	}
	a := u.addr.Load()
	if a == nil {
		return fmt.Errorf("udp peer unknown")
	}
	_, err := u.lan.c.WriteToUDP(pkt, a)
	return err
}

// ready switches video to UDP (MsgUDPReady).
func (u *hostUDP) ready() {
	u.sendMu.Lock()
	if u.live {
		u.sendMu.Unlock()
		return
	}
	u.live = true
	u.liveA.Store(true)
	u.sendMu.Unlock()
	u.lastRecv.Store(time.Now().UnixNano())
	u.hs.needFull.Store(true)
	u.h.logf("画面改走 UDP（%s），纠错冗余 %d%%", udpKindLabel(u.kind), u.permille.Load()/10)
	go u.sentLoop()
}

// sendVideo sends one access unit over UDP. It returns false when UDP is not
// live, and the caller then uses the reliable stream.
func (u *hostUDP) sendVideo(id uint32, payload []byte) (bool, error) {
	u.sendMu.Lock()
	defer u.sendMu.Unlock()
	if !u.live {
		return false, nil
	}
	pkts, _, err := buildShardPackets(u.hs.conn.udp, id, payload, int(u.permille.Load()))
	if err != nil {
		return true, err
	}
	for _, p := range pkts {
		u.pace(len(p))
		if u.testDrop != nil && u.testDrop() {
			continue
		}
		if err := u.write(p); err != nil {
			// A transient send error (buffer full) is just loss.
			continue
		}
	}
	u.shardsSent.Add(uint32(len(pkts)))
	u.lastID.Store(id)
	return true, nil
}

// pace spreads a big frame over time instead of dumping it on the network
// at once, which overflows router queues and Wi-Fi.
func (u *hostUDP) pace(n int) {
	rate := float64(u.kbps.Load()) * 1000 / 8 * 3
	if rate < udpPaceMinBps {
		rate = udpPaceMinBps
	}
	now := time.Now()
	if u.tokensAt.IsZero() {
		u.tokens, u.tokensAt = udpPaceBurst, now
	}
	u.tokens += now.Sub(u.tokensAt).Seconds() * rate
	u.tokensAt = now
	if u.tokens > udpPaceBurst {
		u.tokens = udpPaceBurst
	}
	u.tokens -= float64(n)
	if u.tokens < 0 {
		wait := time.Duration(-u.tokens / rate * float64(time.Second))
		if wait >= time.Millisecond {
			time.Sleep(wait)
		}
	}
}

// stop returns video to the reliable stream and tells the viewer which frame
// id was the last one sent over UDP.
func (u *hostUDP) stop(reason string) {
	u.sendMu.Lock()
	if !u.live {
		u.sendMu.Unlock()
		return
	}
	u.live = false
	u.liveA.Store(false)
	last := u.hs.framesSent.Load()
	msg := append(encodeU32(last), reason...)
	_ = u.hs.conn.WriteMsg(MsgUDPOff, msg)
	u.sendMu.Unlock()
	u.hs.needFull.Store(true)
	u.h.logf("画面改回原来的连接：%s", reason)
}

func (u *hostUDP) isLive() bool {
	u.sendMu.Lock()
	defer u.sendMu.Unlock()
	return u.live
}

// sentLoop announces the newest frame id while frames are unacknowledged,
// so the viewer can give up frames that vanished entirely, and watches the
// viewer's keepalives.
func (u *hostUDP) sentLoop() {
	t := time.NewTicker(udpSentEvery)
	defer t.Stop()
	var announced uint32
	for {
		select {
		case <-u.hs.stop:
			return
		case <-t.C:
		}
		if !u.isLive() {
			return
		}
		if time.Since(time.Unix(0, u.lastRecv.Load())) > udpDeadAfter {
			u.stop("超过 4 秒没收到控制端的 UDP 心跳")
			return
		}
		last := u.lastID.Load()
		if last != announced && newer(last, u.hs.framesAcked.Load()) {
			_ = u.hs.conn.WriteMsg(MsgUDPSent, encodeU32(last))
			announced = last
		}
	}
}

// onStats adapts the parity to the measured loss and gives up UDP when it
// does not work (MsgUDPStats).
func (u *hostUDP) onStats(s udpStats) {
	sent := u.shardsSent.Load()
	dSent := sent - u.prevSent
	dRecv := s.Shards - u.prevStats.Shards
	dLost := s.Lost - u.prevStats.Lost
	dOK := s.Delivered - u.prevStats.Delivered
	u.prevSent, u.prevStats = sent, s
	if !u.isLive() || dSent < 20 {
		return
	}
	if dRecv == 0 {
		u.deadReports++
		if u.deadReports >= 2 {
			u.stop("控制端收不到 UDP 画面")
		}
		return
	}
	u.deadReports = 0

	loss := 1 - float64(dRecv)/float64(dSent)
	if loss < 0 {
		loss = 0
	}
	target := int32(loss*2000) + udpMinPermille
	if target > udpMaxPermille {
		target = udpMaxPermille
	}
	cur := u.permille.Load()
	next := (cur*3 + target) / 4
	if target > cur {
		next = target // react to loss at once, relax slowly
	}
	u.permille.Store(next)
	if loss >= 0.05 && time.Since(u.lossLogAt) >= udpLossLogEvery {
		u.lossLogAt = time.Now()
		u.h.logf("UDP 丢包约 %.0f%%，纠错冗余调到 %d%%", loss*100, next/10)
	}

	if dLost+dOK > 0 && float64(dLost)/float64(dLost+dOK) > 0.3 {
		u.lossReports++
		if u.lossReports >= 3 {
			u.stop(fmt.Sprintf("UDP 丢包过多（约 %.0f%%）", loss*100))
		}
	} else {
		u.lossReports = 0
	}
}
