package session

import "time"

type statsInput struct {
	nativeW, nativeH int
	sentW, sentH     int
	level            int
	maxWidth         int
	quality          int
	fps              int
	ratio            float64
	native           bool
	elapsed          time.Duration
}

// sendStats reports the host's pipeline to the viewer (MsgHostStats).
func (h *Host) sendStats(hs *hostSession, vs *hostVideo, in statsInput) {
	capMs, _ := hs.capTimer.take()
	encMs, encN := hs.encTimer.take()
	s := HostStats{
		NativeW: in.nativeW, NativeH: in.nativeH,
		SentW: in.sentW, SentH: in.sentH,
		Level:     in.level,
		UserW:     int(hs.maxWidth.Load()),
		UserFPS:   int(hs.fps.Load()),
		FPS:       in.fps,
		CaptureMs: capMs,
		EncodeMs:  encMs,
		Backend:   "GDI",
	}
	if in.native {
		s.Backend = "DXGI"
	}
	if in.elapsed > 0 {
		s.Encoded = float64(encN) / in.elapsed.Seconds()
	}
	on, _, excess, ratio := hs.qos.status()
	s.QoS, s.QueueMs, s.Ratio = on, excess, ratio
	if vs.active() {
		s.Codec = CodecName(vs.codec)
		if vs.enc != nil {
			s.Codec = CodecName(vs.encCodec)
			s.Encoder = vs.enc.Name()
			s.Hardware = vs.enc.Hardware()
		}
		s.Kbps = vs.kbps
		s.WidthCap = vs.widthCap
	} else {
		s.Codec = "JPEG"
		s.JPEGQ = in.quality
		s.UserQ = int(hs.jpegQuality.Load())
	}
	if s.SentW < 0 {
		s.SentW, s.SentH = 0, 0
	}
	_ = hs.conn.WriteMsg(MsgHostStats, encodeHostStats(s))
}
