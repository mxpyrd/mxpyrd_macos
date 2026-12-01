package session

import (
	"crypto/rand"
	"net"
	"time"

	"mxpyrd/internal/dgram"
)

// Viewer side of video over UDP, see udpvideo.go.

const (
	udpHelloEvery   = 200 * time.Millisecond
	udpHelloTimeout = 3 * time.Second
	udpReportEvery  = time.Second
	udpKeyReqEvery  = 300 * time.Millisecond
)

// udpConnPath is a connected UDP socket used as a datagram path (LAN).
type udpConnPath struct{ c *net.UDPConn }

func (p udpConnPath) WritePacket(b []byte) error       { _, err := p.c.Write(b); return err }
func (p udpConnPath) ReadPacket(b []byte) (int, error) { return p.c.Read(b) }
func (p udpConnPath) Close() error                     { return p.c.Close() }

type clientUDP struct {
	c      *Client
	path   dgram.Path
	kind   byte
	asm    *udpReassembler
	events chan udpEvent
	ack    chan []byte
	done   chan struct{}
}

func udpKindLabel(kind byte) string {
	if kind == udpKindP2P {
		return "P2P"
	}
	return "局域网"
}

// offerUDP asks the host for a datagram path (called from Start).
func (c *Client) offerUDP() {
	if c.opts.NoUDP || c.opts.Video == nil || c.conn.udp == nil {
		return
	}
	c.enqueueImportant(MsgUDPOffer, encodeUDPOffer(udpFlagRFI))
}

// handleUDPAccept runs on its own goroutine: it opens the path, proves it
// works both ways and tells the host to switch.
func (c *Client) handleUDPAccept(payload []byte) {
	kind, port, flags, ok := decodeUDPAcceptFlags(payload)
	if !ok || kind == udpKindNone {
		return
	}
	c.udpRFI.Store(flags&udpFlagRFI != 0)
	var path dgram.Path
	switch kind {
	case udpKindP2P:
		path = pathOf(c.conn.raw)
	case udpKindLAN:
		ta, ok := c.conn.raw.RemoteAddr().(*net.TCPAddr)
		if !ok || port <= 0 {
			return
		}
		uc, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: ta.IP, Port: port, Zone: ta.Zone})
		if err != nil {
			c.logf("UDP 画面通道打开失败：%v，画面继续走 TCP", err)
			return
		}
		_ = uc.SetReadBuffer(4 << 20)
		path = udpConnPath{uc}
	}
	if path == nil {
		return
	}
	u := &clientUDP{c: c, path: path, kind: kind, events: make(chan udpEvent, 16),
		ack: make(chan []byte, 1), done: make(chan struct{})}
	u.asm = newUDPReassembler(func(ev udpEvent) {
		select {
		case u.events <- ev:
		case <-u.done:
		}
	})
	c.udpMu.Lock()
	if c.udp != nil || c.isDone() {
		c.udpMu.Unlock()
		_ = path.Close()
		return
	}
	c.udp = u
	c.udpMu.Unlock()

	go u.readLoop()
	go u.decodeLoop()

	nonce := make([]byte, 8)
	_, _ = rand.Read(nonce)
	hello := append([]byte{udpHello}, nonce...)
	deadline := time.NewTimer(udpHelloTimeout)
	defer deadline.Stop()
	t := time.NewTicker(udpHelloEvery)
	defer t.Stop()
	for {
		_ = path.WritePacket(c.conn.udp.seal(nil, hello))
		select {
		case got := <-u.ack:
			if string(got) != string(nonce) {
				continue
			}
			c.enqueueImportant(MsgUDPReady, nil)
			if c.udpRFI.Load() {
				c.logf("画面改走 UDP（%s）：丢包用纠错码补，补不回就让被控端改用已收到的帧作参考（不支持时等关键帧），不再重传等待", udpKindLabel(kind))
			} else {
				c.logf("画面改走 UDP（%s）：丢包用纠错码补，补不回就跳过等下一个关键帧，不再重传等待", udpKindLabel(kind))
			}
			go u.reportLoop()
			return
		case <-t.C:
		case <-deadline.C:
			c.logf("UDP 不通（%s），画面继续走原来的连接", udpKindLabel(kind))
			u.close()
			return
		case <-u.done:
			return
		}
	}
}

func (u *clientUDP) close() {
	select {
	case <-u.done:
		return
	default:
	}
	close(u.done)
	if u.kind == udpKindLAN {
		_ = u.path.Close()
	}
	u.c.udpMu.Lock()
	if u.c.udp == u {
		u.c.udp = nil
	}
	u.c.udpMu.Unlock()
}

func (u *clientUDP) readLoop() {
	buf := make([]byte, udpMaxPacket+64)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	go func() {
		for {
			select {
			case <-u.done:
				return
			case <-tick.C:
				u.asm.tick()
			}
		}
	}()
	for {
		n, err := u.path.ReadPacket(buf)
		if err != nil {
			select {
			case <-u.done:
			default:
				if u.kind == udpKindLAN {
					// ICMP port unreachable and similar: keep listening
					// until the session decides.
					time.Sleep(20 * time.Millisecond)
					continue
				}
			}
			return
		}
		plain, err := u.c.conn.udp.open(buf[:n])
		if err != nil {
			continue
		}
		switch plain[0] {
		case udpShard:
			u.asm.addShard(plain)
		case udpAudio:
			u.c.pushAudio(plain[1:], true)
		case udpHelloAck:
			if len(plain) >= 9 {
				select {
				case u.ack <- append([]byte(nil), plain[1:9]...):
				default:
				}
			}
		}
	}
}

func (u *clientUDP) decodeLoop() {
	for {
		select {
		case <-u.done:
			return
		case ev := <-u.events:
			u.c.deliverUDP(ev)
		}
	}
}

// reportLoop keeps the host's view of the path alive: a keepalive datagram
// (it proves viewer -> host still works and keeps NAT mappings open) and the
// reception statistics over the reliable stream.
func (u *clientUDP) reportLoop() {
	t := time.NewTicker(udpReportEvery)
	defer t.Stop()
	for {
		select {
		case <-u.done:
			return
		case <-t.C:
			_ = u.path.WritePacket(u.c.conn.udp.seal(nil, []byte{udpKeepalive}))
			u.c.enqueueImportant(MsgUDPStats, u.asm.snapshot().encode())
		}
	}
}

// deliverUDP feeds one reassembled frame to the decoder and acknowledges it
// with its frame id, so the host's in-flight window counts lost frames too.
func (c *Client) deliverUDP(ev udpEvent) {
	c.videoMu.Lock()
	defer c.videoMu.Unlock()
	if c.udpOff {
		return
	}
	c.udpLive = true
	if ev.gap {
		c.onUDPGap(ev)
	}
	if c.rfiWait && (time.Since(c.rfiSince) > rfiTimeout || time.Since(c.rfiStart) > rfiMaxWait) {
		c.rfiWait = false
		c.rfiTimeouts++
		c.waitKey = true
		c.logf("丢帧恢复：没等到恢复帧，改为请求关键帧")
	}
	if ev.payload != nil {
		c.handleVideo(ev.payload)
	}
	c.lastUDPID, c.udpIDSeen = ev.id, true
	if c.waitKey {
		c.requestKeyThrottled()
	}
	if newer(ev.id, c.framesSeen) {
		c.framesSeen = ev.id
	}
	c.enqueueImportant(MsgFrameAck, encodeU32(c.framesSeen))
}

// rfiTimeout is how long the viewer waits for the host's recovery frame
// before it falls back to asking for a keyframe.
// A wait that keeps losing recovery frames ends after rfiMaxWait.
const (
	rfiTimeout = 500 * time.Millisecond
	rfiMaxWait = 1500 * time.Millisecond
)

// onUDPGap handles frames lost before ev (and ev itself when it carries no
// payload). With a host that accepts MsgRFI and a decoder that is in sync,
// it reports the lost frame ids and keeps decoding without showing frames
// until the recovery frame arrives; otherwise it waits for a keyframe.
// Called with videoMu held.
func (c *Client) onUDPGap(ev udpEvent) {
	last := ev.id
	if ev.payload != nil {
		last = ev.id - 1
	}
	gt, _ := c.vdec.(GapTolerantDecoder)
	if !c.udpRFI.Load() || gt == nil || !gt.ToleratesGaps() || c.waitKey || !c.udpIDSeen || !newer(last, c.lastUDPID) {
		c.waitKey = true
		c.rfiWait = false
		return
	}
	first := c.lastUDPID + 1
	if !c.rfiWait {
		c.rfiWait, c.rfiStart = true, time.Now()
	}
	c.rfiSince = time.Now()
	c.enqueueImportant(MsgRFI, encodeRFI(first, last))
}

// rfiRecovered ends a wait for the recovery frame.
func (c *Client) rfiRecovered(byKey bool) {
	c.rfiWait = false
	if byKey {
		return
	}
	c.rfiOK++
	if c.rfiOK == 1 || time.Since(c.rfiLogAt) >= 30*time.Second {
		c.rfiLogAt = time.Now()
		c.logf("丢帧恢复：被控端改用已收到的帧作参考，%d ms 恢复，未请求关键帧（累计 %d 次）",
			time.Since(c.rfiStart).Milliseconds(), c.rfiOK)
	}
}

func (c *Client) requestKeyThrottled() {
	if time.Since(c.lastKeyReq) < udpKeyReqEvery {
		return
	}
	c.lastKeyReq = time.Now()
	c.requestKey()
}

// handleUDPOff returns to video over the reliable stream (MsgUDPOff).
func (c *Client) handleUDPOff(payload []byte) {
	c.udpMu.Lock()
	u := c.udp
	c.udpMu.Unlock()
	c.videoMu.Lock()
	c.udpOff = true
	c.udpLive = false
	c.waitKey = true
	c.rfiWait = false
	if len(payload) >= 4 {
		if id := beU32(payload); newer(id, c.framesSeen) {
			c.framesSeen = id
		}
	}
	c.videoMu.Unlock()
	if u != nil {
		u.close()
	}
	if len(payload) > 4 {
		c.logf("画面改回原来的连接：%s", string(payload[4:]))
	}
}

func (c *Client) handleUDPSent(payload []byte) {
	c.udpMu.Lock()
	u := c.udp
	c.udpMu.Unlock()
	if u != nil && len(payload) >= 4 {
		u.asm.noteSent(beU32(payload))
	}
}

func (c *Client) closeUDP() {
	c.udpMu.Lock()
	u := c.udp
	c.udpMu.Unlock()
	if u != nil {
		u.close()
	}
}

func beU32(b []byte) uint32 {
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}
