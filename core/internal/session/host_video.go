package session

import (
	"time"
)

// Video streaming on the host side (H.264 / H.265 through a
// VideoEncoderFactory, Media Foundation on Windows).
//
// The viewer announces what it can decode with MsgCodecCaps; the read loop
// picks a codec (chooseCodec) and hands it to the capture loop through
// hostSession.codecWant. In video mode the capture loop encodes the whole
// captured frame whenever it changed and sends it as MsgVideo; MsgVideo is
// counted and acknowledged exactly like MsgFrame, so the in-flight window and
// the QoS controller keep working. QoS drives the bitrate instead of the JPEG
// quality. Any encoder failure falls back to software encoding and then to
// the JPEG path, which stays the default for older peers.

const (
	// videoRefineFrames re-encodes a picture that stopped changing a few
	// times, so a frame squeezed by the rate control sharpens up instead of
	// staying blurry. After that a static screen costs no bandwidth.
	videoRefineFrames = 3
	videoRefineDelay  = 150 * time.Millisecond
	// videoBitrateLogEvery rate-limits the bitrate log lines.
	videoBitrateLogEvery = 5 * time.Second
	// videoRetryWidth is the width tried once when no encoder accepts the
	// native size (Windows 7's software H.264 encoder stops at 1920x1088).
	videoRetryWidth = 1920
	// videoReinitEvery bounds how often an encoder without runtime bitrate
	// control is recreated for a new bitrate (each recreation costs an IDR).
	videoReinitEvery = 10 * time.Second
)

type hostVideo struct {
	h  *Host
	hs *hostSession

	codec      byte  // negotiated codec, CodecJPEG while video is off
	viewerCaps uint8 // what the viewer can decode, for the H.265 -> H.264 retry

	enc      VideoEncoder
	encCodec byte
	w, ht    int
	kbps     int
	hwFailed bool
	widthCap int // capture width limit after an encoder refused the size

	refine     int // refinement re-encodes left for the current picture
	pending    int // inputs the encoder holds without output yet
	flush      int // extra inputs allowed to flush a buffering encoder
	lastChange time.Time

	// Rate control: encoders budget bits per frame as bitrate / fps. When
	// capture cannot keep up with the target frame rate (GDI on a VM takes
	// ~50 ms a frame against a 60 fps target), each frame would get a
	// fraction of its share and the picture stays blurred. tickStart is set
	// by the capture loop; tickCost is the smoothed full cost (capture, diff,
	// encode) of a tick with a new picture.
	tickStart time.Time
	tickCost  float64 // ms, EMA
	rateBoost float64 // bitrate multiplier given to the encoder

	lastBoostLog time.Time

	// Reference frame invalidation, see the end of this file.
	rfiLog   [rfiHistory]rfiEntry
	rfiCarry bool // the next frame sent is a recovery frame
	rfiDone  int
	rfiKey   int
	rfiLogAt time.Time

	loggedKbps   int
	lastLog      time.Time
	lastReinit   time.Time
	bitrateFixed bool // the encoder rejected runtime bitrate changes
}

func (v *hostVideo) active() bool {
	return v.codec != CodecJPEG && v.h.opts.Video != nil
}

func (v *hostVideo) closeEncoder() {
	if v.enc != nil {
		v.enc.Close()
		v.enc = nil
	}
	v.resetRFI()
	v.pending = 0
	v.refine = 0
	v.flush = 0
}

func (v *hostVideo) close() {
	v.closeEncoder()
}

// switchTo applies a new negotiation result.
func (v *hostVideo) switchTo(codec byte, viewerCaps uint8) {
	v.viewerCaps = viewerCaps
	if codec == v.codec {
		return
	}
	wasVideo := v.codec != CodecJPEG
	v.closeEncoder()
	v.codec = codec
	if codec == CodecJPEG && wasVideo {
		v.h.logf("视频编码：已切回 JPEG")
		_ = v.hs.conn.WriteMsg(MsgCodecInfo, encodeCodecInfo(CodecInfo{Codec: CodecJPEG, Name: "JPEG"}))
	}
}

// fallback gives up on video for this session and tells the viewer.
func (v *hostVideo) fallback(reason string) {
	v.h.logf("视频编码不可用，回退 JPEG：%s", reason)
	v.closeEncoder()
	v.codec = CodecJPEG
	_ = v.hs.conn.WriteMsg(MsgCodecInfo, encodeCodecInfo(CodecInfo{Codec: CodecJPEG, Name: "JPEG"}))
}

// Results of ensureEncoder.
const (
	encReady = iota
	encAbandon
	encRetrySmaller
)

// ensureEncoder (re)creates the encoder for a w x h picture.
func (v *hostVideo) ensureEncoder(w, h, kbps int) int {
	if v.enc != nil && v.w == w && v.ht == h && v.encCodec == v.codec {
		return encReady
	}
	v.closeEncoder()
	fps := int(v.hs.fps.Load())
	if fps < 1 {
		fps = 15
	}
	for {
		enc, err := v.h.opts.Video.NewEncoder(v.codec, w, h, fps, kbps, !v.hwFailed)
		if err == nil {
			v.enc, v.encCodec, v.w, v.ht, v.kbps = enc, v.codec, w, h, kbps
			v.loggedKbps, v.lastLog, v.lastReinit = kbps, time.Now(), time.Now()
			v.h.logf("视频编码：%s，%s编码器「%s」，%dx%d，%d kbps",
				CodecName(v.codec), hwLabel(enc.Hardware()), enc.Name(), w, h, kbps)
			_ = v.hs.conn.WriteMsg(MsgCodecInfo, encodeCodecInfo(CodecInfo{
				Codec: v.codec, Hardware: enc.Hardware(), Name: enc.Name(),
			}))
			return encReady
		}
		v.h.logf("创建 %s 编码器失败（%dx%d）：%v", CodecName(v.codec), w, h, err)
		if v.codec == CodecH265 && v.viewerCaps&CodecCapH264 != 0 &&
			v.h.opts.Video.EncoderCaps()&CodecCapH264 != 0 {
			v.codec = CodecH264
			continue
		}
		if w > videoRetryWidth && v.widthCap == 0 {
			v.widthCap = videoRetryWidth
			v.h.logf("视频编码：改为宽度 %d 重试", videoRetryWidth)
			return encRetrySmaller
		}
		v.fallback("无法创建编码器")
		return encAbandon
	}
}

// updateBitrate follows the QoS target, rate-limiting log lines and encoder
// re-creation.
func (v *hostVideo) updateBitrate(kbps int, ratio float64, fps int) {
	if v.enc == nil || kbps == v.kbps {
		return
	}
	diff := absInt(kbps - v.kbps)
	if diff*10 < v.kbps {
		return // below 10 %: not worth touching the encoder
	}
	if !v.bitrateFixed {
		if err := v.enc.SetBitrate(kbps); err != nil {
			v.bitrateFixed = true
			v.h.logf("编码器不支持运行时调整码率（%v），改为按需重建编码器", err)
		} else {
			v.kbps = kbps
		}
	}
	if v.bitrateFixed {
		if diff*10 < v.kbps*3 || time.Since(v.lastReinit) < videoReinitEvery {
			return
		}
		// Recreated on the next frame with the new bitrate (starts with an IDR).
		v.closeEncoder()
		v.kbps = kbps
		v.lastReinit = time.Now()
	}
	if time.Since(v.lastLog) >= videoBitrateLogEvery && absInt(kbps-v.loggedKbps)*10 >= v.loggedKbps {
		v.h.logf("网络自适应：视频码率 %d kbps，帧率 %d（比例 %.2f）", kbps, fps, ratio)
		v.loggedKbps, v.lastLog = kbps, time.Now()
	}
}

// encode compresses img (nil re-encodes the previous picture) and sends the
// result. ok=false means video was abandoned and the caller must continue
// with JPEG; err is a connection failure.
func (v *hostVideo) encode(img *Image, forceKey bool, level int, ratio float64, fps int) (ok bool, err error) {
	w, h := v.w, v.ht
	if img != nil {
		w, h = img.Width, img.Height
	}
	target := videoBitrateKbps(w, h, level, ratio)
	if m := int(v.hs.maxKbps.Load()); m > 0 {
		// The sound shares the cap (v1.19).
		if a := int(v.hs.audioKbps.Load()); a > 0 {
			m -= a
			if m < 100 {
				m = 100
			}
		}
		if target > m {
			target = m
		}
	}
	kbps := v.encoderKbps(target, fps)
	if img == nil {
		if v.enc == nil {
			return true, nil
		}
	} else if r := v.ensureEncoder(w, h, kbps); r != encReady {
		if r == encRetrySmaller {
			v.hs.needFull.Store(true)
		}
		return r == encRetrySmaller, nil
	}
	v.updateBitrate(kbps, ratio, fps)
	if v.enc == nil {
		// The bitrate change closed the encoder; recreate it right away.
		if img == nil {
			return true, nil
		}
		if v.ensureEncoder(w, h, kbps) == encAbandon {
			return false, nil
		}
		if v.enc == nil {
			return true, nil
		}
	}

	if first, ok := v.hs.takeRFI(); ok {
		if !forceKey && v.applyRFI(first) {
			v.rfiCarry = true
			v.noteRFI(true)
		} else {
			if !forceKey {
				v.noteRFI(false)
			}
			forceKey = true
		}
	}
	encStart := time.Now()
	data, key, encErr := v.enc.Encode(img, forceKey)
	if img != nil {
		v.hs.encTimer.add(time.Since(encStart))
		v.noteTickCost()
	}
	if encErr != nil {
		if v.enc.Hardware() && !v.hwFailed {
			v.h.logf("硬件编码器「%s」出错（%v），改用软件编码器", v.enc.Name(), encErr)
			v.hwFailed = true
			v.bitrateFixed = false
			v.closeEncoder()
			v.hs.needFull.Store(true)
			return true, nil
		}
		v.fallback(encErr.Error())
		return false, nil
	}
	if len(data) == 0 {
		v.pending++
		return true, nil
	}
	v.pending = 0
	if u := v.hs.udpState(); u != nil {
		u.kbps.Store(int32(v.kbps))
	}
	recovery := v.rfiCarry && !key
	v.rfiCarry = false
	id, err := v.hs.writeVideo(encodeVideo(VideoFrame{
		Codec: v.encCodec, Key: key, Width: v.w, Height: v.ht, Data: data, Recovery: recovery,
	}))
	v.rememberSent(id)
	return true, err
}

// noteTickCost records how long a tick with a new picture took from the
// start of its capture to the end of its encode.
func (v *hostVideo) noteTickCost() {
	if v.tickStart.IsZero() {
		return
	}
	ms := float64(time.Since(v.tickStart).Microseconds()) / 1000
	if ms <= 0 {
		return
	}
	if v.tickCost == 0 {
		v.tickCost = ms
	} else {
		v.tickCost += (ms - v.tickCost) * 0.2
	}
}

// encoderKbps converts the target bitrate into the value handed to the
// encoder, which assumes the target frame rate: when the host can only
// produce fewer frames, the bitrate is raised by the same factor so each
// frame still gets bitrate / achieved-fps bits. The bytes on the wire stay
// at about the target bitrate.
func (v *hostVideo) encoderKbps(kbps, fps int) int {
	boost := 1.0
	if fps > 0 && v.tickCost > 0 {
		achievable := 1000 / v.tickCost
		if achievable < float64(fps) {
			boost = float64(fps) / achievable
		}
	}
	if boost > videoMaxRateBoost {
		boost = videoMaxRateBoost
	}
	// Quantize so small jitter does not touch the encoder.
	boost = float64(int(boost*4+0.5)) / 4
	if boost < 1 {
		boost = 1
	}
	// Hysteresis: the measured frame rate wobbles by a frame or two, so only
	// follow changes of at least half a step (or a return to 1x), and log at
	// most every videoBoostLogEvery unless the change is large.
	if v.rateBoost == 0 {
		v.rateBoost = 1
	}
	if d := boost - v.rateBoost; d >= 0.5 || d <= -0.5 || (boost == 1 && v.rateBoost != 1) {
		big := d >= 1 || d <= -1
		if big || time.Since(v.lastBoostLog) >= videoBoostLogEvery {
			v.h.logf("采集帧率约 %.0f fps（目标 %d），编码器码率按 %.2f 倍补偿，实际约 %d kbps",
				1000/v.tickCost, fps, boost, kbps)
			v.lastBoostLog = time.Now()
		}
		v.rateBoost = boost
	}
	boost = v.rateBoost
	k := int(float64(kbps)*boost + 0.5)
	if k > videoMaxKbps {
		k = videoMaxKbps
	}
	return k
}

// videoMaxRateBoost caps the frame-rate compensation (60 fps target at 15
// fps achieved).
const videoMaxRateBoost = 4.0

const videoBoostLogEvery = 30 * time.Second

// changed encodes a new picture.
func (v *hostVideo) changed(img *Image, forceKey bool, level int, ratio float64, fps int) (bool, error) {
	v.refine = videoRefineFrames
	v.flush = 8
	v.lastChange = time.Now()
	return v.encode(img, forceKey, level, ratio, fps)
}

// idle runs on ticks without a new picture: it honours a pending keyframe
// request, flushes frames the encoder buffered and refines the last picture.
// It reports whether the keyframe request was served.
func (v *hostVideo) idle(forceKey bool, level int, ratio float64, fps int) (keyDone bool, ok bool, err error) {
	if v.enc == nil {
		return false, true, nil
	}
	switch {
	case forceKey:
		ok, err = v.encode(nil, true, level, ratio, fps)
		return true, ok, err
	case v.hs.rfiPend.Load() != 0:
		// A lost frame on a static screen: send the recovery frame now.
		ok, err = v.encode(nil, false, level, ratio, fps)
		return false, ok, err
	case time.Since(v.lastChange) >= videoRefineDelay && (v.refine > 0 || (v.pending > 0 && v.flush > 0)):
		// Refinement, or a buffering encoder that needs more input to push
		// the last picture out.
		if v.refine > 0 {
			v.refine--
		} else {
			v.flush--
		}
		ok, err = v.encode(nil, false, level, ratio, fps)
		return false, ok, err
	}
	return false, true, nil
}

// writeVideo sends one MsgVideo and counts it for pacing like writeFrame.
// Over UDP the frame id is the same counter, so the viewer's cumulative
// acknowledgements cover frames it had to give up.
func (hs *hostSession) writeVideo(payload []byte) (uint32, error) {
	id := hs.framesSent.Add(1)
	hs.qos.onSend(id)
	if u := hs.udpState(); u != nil {
		if sent, err := u.sendVideo(id, payload); sent {
			if err != nil {
				u.stop("UDP 发送失败：" + err.Error())
				return id, hs.conn.WriteMsg(MsgVideo, payload)
			}
			return id, nil
		}
	}
	return id, hs.conn.WriteMsg(MsgVideo, payload)
}

// Reference frame invalidation (v1.18, borrowed from Sunshine / Moonlight).
//
// When the viewer loses a frame on the UDP channel it reports the lost frame
// ids (MsgRFI) instead of asking for a keyframe. If the encoder supports it
// (libx264 with an enlarged DPB, see ff_codec.c), the host makes it stop
// referencing the lost frame and everything after it; the next frame then
// references the newest frame the viewer did receive and is flagged
// videoFlagRecovery, so the viewer resumes after one ordinary-sized frame. A
// keyframe after every loss is several times larger and, on a link that is
// already dropping packets, often lost itself. Encoders that cannot do this
// (NVENC / AMF / Quick Sync through FFmpeg, Media Foundation) answer with a
// keyframe exactly as before.

// rfiHistory is how many sent frames keep their encoder sequence number.
const rfiHistory = 128

type rfiEntry struct {
	id  uint32
	seq int64
	ok  bool
}

// queueRFI records a viewer's request; the earliest lost frame wins when
// several arrive before the capture loop takes them.
func (hs *hostSession) queueRFI(first uint32) {
	for {
		cur := hs.rfiPend.Load()
		if cur != 0 && !newer(uint32(cur), first) {
			return // an earlier frame is already queued
		}
		if hs.rfiPend.CompareAndSwap(cur, 1<<32|uint64(first)) {
			return
		}
	}
}

func (hs *hostSession) takeRFI() (first uint32, ok bool) {
	v := hs.rfiPend.Swap(0)
	if v == 0 {
		return 0, false
	}
	return uint32(v), true
}

// rememberSent maps a sent frame id to the encoder's sequence number.
func (v *hostVideo) rememberSent(id uint32) {
	ri, ok := v.enc.(RefInvalidator)
	if !ok || !ri.CanInvalidate() {
		return
	}
	v.rfiLog[id%rfiHistory] = rfiEntry{id: id, seq: ri.LastSeq(), ok: true}
}

// applyRFI invalidates frame first and everything after it. false means the
// caller must send a keyframe instead.
func (v *hostVideo) applyRFI(first uint32) bool {
	ri, ok := v.enc.(RefInvalidator)
	if !ok || !ri.CanInvalidate() {
		return false
	}
	e := v.rfiLog[first%rfiHistory]
	if !e.ok || e.id != first || e.seq < 0 {
		return false
	}
	return ri.InvalidateFrom(e.seq)
}

// resetRFI forgets the sequence numbers of a closed encoder.
func (v *hostVideo) resetRFI() {
	for i := range v.rfiLog {
		v.rfiLog[i] = rfiEntry{}
	}
	v.rfiCarry = false
}

// noteRFI counts the outcome and logs it now and then.
func (v *hostVideo) noteRFI(done bool) {
	if done {
		v.rfiDone++
	} else {
		v.rfiKey++
	}
	if v.rfiDone+v.rfiKey == 1 || time.Since(v.rfiLogAt) >= 30*time.Second {
		v.rfiLogAt = time.Now()
		if done {
			v.h.logf("丢帧恢复：参考帧失效，从控制端已收到的帧继续编码，不发关键帧（累计成功 %d 次，改发关键帧 %d 次）", v.rfiDone, v.rfiKey)
		} else {
			v.h.logf("丢帧恢复：编码器「%s」不支持参考帧失效，改发关键帧（累计成功 %d 次，改发关键帧 %d 次）", v.enc.Name(), v.rfiDone, v.rfiKey)
		}
	}
}
