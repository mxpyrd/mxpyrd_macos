package session

import (
	"encoding/binary"
	"time"

	"mxpyrd/internal/audio"
)

// Remote sound (v1.19, the RustDesk / Sunshine way): the host captures its
// default playback device (WASAPI loopback) in the same process that
// captures the screen, and sends 20 ms Opus frames (in-band FEC, silence
// not sent). The frames take the UDP video path when it is live (LAN UDP
// or the P2P hole-punched socket), otherwise the reliable connection; the
// relay gets 32 kbps, direct paths 64 kbps, and the sound bitrate is taken
// out of the viewer's video bitrate cap.
//
// Negotiation (capability exchange; older peers ignore unknown messages):
//
//	viewer -> host  MsgAudioReq   [version][want 0/1]   at start and on toggle
//	host -> viewer  MsgAudioState [state][kbps u16]     on every change
//	host -> viewer  MsgAudio      packet (audio.AppendPacket) on the stream
//	host -> viewer  datagram      [udpAudio] packet     on the UDP path
//
// A viewer without sound support never sends MsgAudioReq, so the host never
// captures; a host older than v1.19 never answers, so the viewer shows
// nothing and plays nothing.
const (
	MsgAudioState byte = 0x1A // host -> viewer
	MsgAudio      byte = 0x1B // host -> viewer
	MsgAudioReq   byte = 0x31 // viewer -> host

	audioVersion = 1

	// udpAudio is the datagram plaintext type for a sound packet.
	udpAudio = 5
)

// AudioState is the host's answer about its sound.
type AudioState byte

const (
	AudioOff         AudioState = 0 // the viewer did not ask (or turned it off)
	AudioOn          AudioState = 1 // capturing; packets flow while sound plays
	AudioDenied      AudioState = 2 // the host's user does not allow sound
	AudioNoDevice    AudioState = 3 // no playback device / Windows Audio off
	AudioUnsupported AudioState = 4 // the host build has no sound support
	AudioStarting    AudioState = 5 // opening the device
)

func encodeAudioState(st AudioState, kbps int) []byte {
	b := []byte{byte(st), 0, 0}
	binary.BigEndian.PutUint16(b[1:], uint16(kbps))
	return b
}

func decodeAudioState(b []byte) (AudioState, int, bool) {
	if len(b) < 3 {
		return 0, 0, false
	}
	return AudioState(b[0]), int(binary.BigEndian.Uint16(b[1:])), true
}

// isRelayed reports whether raw goes through the public relay server.
func isRelayed(raw interface{}) bool {
	if p, ok := raw.(interface{ Path() string }); ok {
		return p.Path() == "relay"
	}
	return false
}

// ---- host side ----

// SetAllowAudio is the host's 「允许传声音」 setting: it applies to new
// connections and to the current one.
func (h *Host) SetAllowAudio(v bool) {
	h.allowAudio.Store(v)
	h.SetSessionAudio(v)
}

// AllowAudio reports the setting.
func (h *Host) AllowAudio() bool { return h.allowAudio.Load() }

// SetSessionAudio allows or stops sound for the current viewer only (the
// connection panel's 「声音」 switch).
func (h *Host) SetSessionAudio(v bool) {
	h.mu.Lock()
	hs := h.sess
	h.mu.Unlock()
	if hs == nil || hs.audioAllow.Swap(v) == v {
		return
	}
	if v {
		h.logf("本机用户允许对方听到本机声音")
	} else {
		h.logf("本机用户关闭了对方的声音")
	}
	h.updateAudio(hs)
}

// SessionAudio reports whether the current viewer may hear this computer.
func (h *Host) SessionAudio() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sess != nil && h.sess.audioAllow.Load()
}

// SetMuteLocal is 「远程时本机静音」, used the next time sound starts.
func (h *Host) SetMuteLocal(v bool) { h.muteLocal.Store(v) }

// AudioSupported reports whether this host can send sound at all.
func (h *Host) AudioSupported() bool { return h.opts.Audio != nil }

func (hs *hostSession) sendAudioState(st AudioState, kbps int) {
	hs.audioMu.Lock()
	if hs.audioSent == int(st) && hs.audioSentKbps == kbps {
		hs.audioMu.Unlock()
		return
	}
	hs.audioSent, hs.audioSentKbps = int(st), kbps
	hs.audioMu.Unlock()
	hs.sendCtrl(MsgAudioState, encodeAudioState(st, kbps))
}

func (h *Host) handleAudioReq(hs *hostSession, payload []byte) {
	if len(payload) < 2 || payload[0] < 1 {
		return
	}
	hs.audioAsked.Store(true)
	hs.audioWant.Store(payload[1] != 0)
	h.updateAudio(hs)
}

// audioKbpsFor picks the bitrate for the session's path.
func audioKbpsFor(hs *hostSession) int {
	if isRelayed(hs.conn.raw) {
		return audio.KbpsRelay
	}
	return audio.KbpsDirect
}

// updateAudio starts or stops the capture to match want / allow and tells
// the viewer.
func (h *Host) updateAudio(hs *hostSession) {
	if !hs.audioAsked.Load() {
		return // only a viewer that asked (v1.19+) hears about sound
	}
	select {
	case <-hs.stop:
		return
	default:
	}
	want := hs.audioWant.Load()
	allow := hs.audioAllow.Load()
	kbps := audioKbpsFor(hs)
	switch {
	case h.opts.Audio == nil:
		hs.stopAudio()
		hs.sendAudioState(AudioUnsupported, 0)
	case !want:
		hs.stopAudio()
		hs.sendAudioState(AudioOff, 0)
	case !allow:
		hs.stopAudio()
		hs.sendAudioState(AudioDenied, 0)
	default:
		hs.audioMu.Lock()
		running := hs.sender != nil
		hs.audioMu.Unlock()
		if running {
			return
		}
		h.startAudio(hs, kbps)
	}
}

func (h *Host) startAudio(hs *hostSession, kbps int) {
	hs.audioMu.Lock()
	if hs.sender != nil {
		hs.audioMu.Unlock()
		return
	}
	path := "直连"
	if isRelayed(hs.conn.raw) {
		path = "中转"
	}
	h.logf("开始向对方传送声音：Opus %d kbps（%s，UDP 画面通道可用时走 UDP）", kbps, path)
	hs.audioKbps.Store(int32(kbps))
	hs.sender = audio.StartSender(audio.SenderConfig{
		Backend:   h.opts.Audio,
		Kbps:      kbps,
		MuteLocal: h.muteLocal.Load(),
		Logf:      h.logf,
		Out:       hs.emitAudio,
		OnState: func(st audio.State) {
			switch st {
			case audio.StateActive:
				hs.sendAudioState(AudioOn, kbps)
			case audio.StateNoDevice:
				hs.sendAudioState(AudioNoDevice, 0)
			}
		},
	})
	hs.audioMu.Unlock()
	hs.sendAudioState(AudioStarting, kbps)
}

// stopAudio stops the capture (if any) without blocking the caller for
// long: the device is released on the sender's own goroutine.
func (hs *hostSession) stopAudio() {
	hs.audioMu.Lock()
	s := hs.sender
	hs.sender = nil
	hs.audioMu.Unlock()
	hs.audioKbps.Store(0)
	if s != nil {
		go s.Close()
	}
}

// emitAudio sends one packet: over UDP when the video datagram path is
// live, otherwise queued for the stream writer (dropping the oldest when the
// connection is backed up: late sound is useless).
func (hs *hostSession) emitAudio(pkt []byte) {
	if u := hs.udpState(); u != nil && u.sendAudio(pkt) {
		hs.audioUDP.Add(1)
		return
	}
	for {
		select {
		case hs.audioQ <- pkt:
			hs.audioTCP.Add(1)
			return
		default:
		}
		select {
		case <-hs.audioQ:
		default:
		}
	}
}

// audioLoop writes queued sound packets to the stream.
func (hs *hostSession) audioLoop() {
	for {
		select {
		case <-hs.stop:
			return
		case p := <-hs.audioQ:
			if err := hs.conn.WriteMsg(MsgAudio, p); err != nil {
				return
			}
		}
	}
}

// sendAudio sends a sound packet as a datagram; false when UDP is not live.
func (u *hostUDP) sendAudio(pkt []byte) bool {
	if !u.liveA.Load() {
		return false
	}
	plain := make([]byte, 0, 1+len(pkt))
	plain = append(plain, udpAudio)
	plain = append(plain, pkt...)
	if u.testDrop != nil && u.testDrop() {
		return true
	}
	_ = u.write(u.hs.conn.udp.seal(nil, plain))
	return true
}

// ---- viewer side ----

// AudioStatus is what the viewer shows about the remote sound.
type AudioStatus struct {
	Supported bool       // this build can play sound
	Enabled   bool       // the user wants to hear it
	Answered  bool       // the host answered (v1.19 or later)
	State     AudioState // the host's last answer
	Kbps      int
	// LocalDevice is false when this computer has no playback device.
	LocalDevice bool
	UDP         bool // the newest packet came as a datagram
	Player      audio.PlayerStats
}

func (c *Client) audioSupported() bool { return c.opts.Audio != nil }

// requestAudio tells the host whether we want sound.
func (c *Client) requestAudio() {
	if !c.audioSupported() {
		return
	}
	want := byte(0)
	if c.audioOn.Load() {
		want = 1
	}
	c.enqueueImportant(MsgAudioReq, []byte{audioVersion, want})
}

// SetAudioEnabled turns playback of the remote sound on or off (toolbar).
func (c *Client) SetAudioEnabled(v bool) {
	if !c.audioSupported() || c.audioOn.Swap(v) == v {
		return
	}
	if !v {
		c.stopPlayer()
	} else if AudioState(c.audioState.Load()) == AudioOn {
		c.startPlayer()
	}
	c.requestAudio()
}

// AudioEnabled reports the toolbar switch.
func (c *Client) AudioEnabled() bool { return c.audioOn.Load() }

func (c *Client) handleAudioState(payload []byte) {
	st, kbps, ok := decodeAudioState(payload)
	if !ok {
		return
	}
	prev := AudioState(c.audioState.Swap(int32(st)))
	c.audioKbps.Store(int32(kbps))
	c.audioAnswered.Store(true)
	if st == AudioOn && c.audioOn.Load() {
		c.startPlayer()
	} else if st != AudioOn && st != AudioStarting {
		c.stopPlayer()
	}
	if prev == st {
		return
	}
	switch st {
	case AudioOn:
		c.logf("对方开始传送声音（Opus %d kbps）", kbps)
	case AudioNoDevice:
		c.logf("对方没有声音设备（或 Windows Audio 服务未运行），听不到对方的声音")
	case AudioDenied:
		c.logf("对方未允许传送声音")
	case AudioUnsupported:
		c.logf("对方的版本不支持声音")
	}
}

func (c *Client) startPlayer() {
	c.audioMu.Lock()
	defer c.audioMu.Unlock()
	if c.player != nil || c.isDone() {
		return
	}
	c.localAudioDev.Store(true)
	p := audio.StartPlayer(audio.PlayerConfig{
		Backend:  c.opts.Audio,
		Logf:     c.logf,
		OnDevice: func(ok bool) { c.localAudioDev.Store(ok) },
	})
	c.player = p
	c.playerPtr.Store(p)
}

func (c *Client) stopPlayer() {
	c.audioMu.Lock()
	p := c.player
	c.player = nil
	c.playerPtr.Store(nil)
	c.audioMu.Unlock()
	if p != nil {
		go p.Close()
	}
}

// pushAudio hands a received packet to the player.
func (c *Client) pushAudio(pkt []byte, udp bool) {
	c.audioViaUDP.Store(udp)
	c.audioLast.Store(time.Now().UnixNano())
	if p := c.playerPtr.Load(); p != nil {
		p.Push(pkt)
	}
}

// AudioStatus returns a snapshot for the status bar.
func (c *Client) AudioStatus() AudioStatus {
	s := AudioStatus{
		Supported:   c.audioSupported(),
		Enabled:     c.audioOn.Load(),
		Answered:    c.audioAnswered.Load(),
		State:       AudioState(c.audioState.Load()),
		Kbps:        int(c.audioKbps.Load()),
		LocalDevice: c.localAudioDev.Load(),
		UDP:         c.audioViaUDP.Load(),
	}
	if p := c.playerPtr.Load(); p != nil {
		s.Player = p.Stats()
	}
	return s
}
