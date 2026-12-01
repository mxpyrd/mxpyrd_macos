package session

import (
	"encoding/binary"
	"fmt"
	"strings"
)

// Video codec identifiers used on the wire (MsgVideo, MsgCodecInfo and the
// preference byte of MsgCodecCaps). CodecJPEG is the classic MsgFrame path.
const (
	CodecJPEG byte = 0
	CodecH264 byte = 1
	CodecH265 byte = 2
)

// Codec capability bits carried by MsgCodecCaps and reported by the
// encoder/decoder factories.
const (
	CodecCapH264 uint8 = 1 << 0
	CodecCapH265 uint8 = 1 << 1

	codecCapAll = CodecCapH264 | CodecCapH265
)

// CodecName returns a short display name for a codec id.
func CodecName(codec byte) string {
	switch codec {
	case CodecH264:
		return "H.264"
	case CodecH265:
		return "H.265"
	default:
		return "JPEG"
	}
}

// CodecCapsString lists the codecs in a capability mask for logging.
func CodecCapsString(caps uint8) string {
	var parts []string
	if caps&CodecCapH264 != 0 {
		parts = append(parts, "H.264")
	}
	if caps&CodecCapH265 != 0 {
		parts = append(parts, "H.265")
	}
	if len(parts) == 0 {
		return "无"
	}
	return strings.Join(parts, "/")
}

func codecCap(codec byte) uint8 {
	switch codec {
	case CodecH264:
		return CodecCapH264
	case CodecH265:
		return CodecCapH265
	}
	return 0
}

// VideoEncoder compresses whole BGRA frames into Annex-B access units.
// Implementations are used from a single goroutine.
type VideoEncoder interface {
	// Encode compresses img. A nil img re-encodes the previous picture, which
	// lets the encoder refine a static screen or flush frames it buffered.
	// forceKey asks for an IDR frame. An empty result means the encoder
	// buffered the input and has nothing to send yet.
	Encode(img *Image, forceKey bool) (data []byte, key bool, err error)
	// SetBitrate changes the target bitrate at runtime.
	SetBitrate(kbps int) error
	Name() string
	Hardware() bool
	Close()
}

// VideoDecoder turns Annex-B access units back into BGRA pictures.
type VideoDecoder interface {
	// Decode feeds one access unit and, when a picture comes out, writes it
	// (cropped to dst's size) into dst and returns true.
	Decode(data []byte, dst *Bitmap) (bool, error)
	Name() string
	Hardware() bool
	Close()
}

// VideoEncoderFactory creates encoders on the host side.
type VideoEncoderFactory interface {
	// EncoderCaps reports the codecs that can be encoded (CodecCap* bits).
	EncoderCaps() uint8
	// NewEncoder creates an encoder for width x height frames. allowHW=false
	// restricts it to a software encoder (used after a hardware failure).
	NewEncoder(codec byte, width, height, fps, kbps int, allowHW bool) (VideoEncoder, error)
}

// VideoDecoderFactory creates decoders on the viewer side.
type VideoDecoderFactory interface {
	// DecoderCaps reports the codecs that can be decoded (CodecCap* bits).
	DecoderCaps() uint8
	NewDecoder(codec byte, width, height int) (VideoDecoder, error)
}

// ParseCodecPref turns the "codec" option (auto / h264 / h265 / jpeg) into
// the capability mask it allows and the preferred codec. auto allows every
// codec and prefers H.264; h265 prefers H.265 but still allows H.264 when
// the other side cannot do H.265; h264 allows H.264 only; jpeg disables
// video streaming. Unknown values behave like auto.
func ParseCodecPref(s string) (mask uint8, pref byte) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "jpeg", "jpg", "off", "none":
		return 0, CodecJPEG
	case "h264", "h.264", "avc":
		return CodecCapH264, CodecH264
	case "h265", "h.265", "hevc":
		return codecCapAll, CodecH265
	default:
		return codecCapAll, CodecH264
	}
}

// chooseCodec decides what the host streams with: a codec both sides
// support, H.265 only when one side explicitly prefers it, otherwise H.264,
// and JPEG when nothing matches.
func chooseCodec(viewerCaps uint8, viewerPref byte, hostCaps uint8, hostPref byte) byte {
	common := viewerCaps & hostCaps & codecCapAll
	if common == 0 {
		return CodecJPEG
	}
	if common&CodecCapH265 != 0 && (hostPref == CodecH265 || viewerPref == CodecH265) {
		return CodecH265
	}
	if common&CodecCapH264 != 0 {
		return CodecH264
	}
	return CodecH265
}

func encodeCodecCaps(caps uint8, pref byte) []byte {
	return []byte{caps, pref}
}

func decodeCodecCaps(payload []byte) (uint8, byte, error) {
	if len(payload) < 1 {
		return 0, 0, ErrProtocol
	}
	pref := CodecH264
	if len(payload) >= 2 {
		pref = payload[1]
	}
	return payload[0] & codecCapAll, pref, nil
}

// VideoFrame is one decoded MsgVideo payload.
type VideoFrame struct {
	Codec  byte
	Key    bool
	Width  int // picture size; the encoded stream may be padded beyond it
	Height int
	Data   []byte // Annex-B access unit
	// Recovery marks the first frame encoded after a reference frame
	// invalidation (MsgRFI): it and every later frame reference only frames
	// the viewer received. Older viewers ignore the flag.
	Recovery bool
}

const (
	videoHeaderSize   = 6 // codec, flags, width, height
	videoFlagKey      = 1 << 0
	videoFlagRecovery = 1 << 1
)

// GapTolerantDecoder is implemented by decoders that keep decoding after
// lost frames (FFmpeg conceals a frame_num gap); only with one does the
// viewer use reference frame invalidation instead of waiting for a keyframe.
type GapTolerantDecoder interface {
	ToleratesGaps() bool
}

// RefInvalidator is implemented by encoders that can stop referencing
// frames the viewer lost (libx264 through x264_encoder_invalidate_reference)
// so a loss costs one ordinary frame instead of a keyframe.
type RefInvalidator interface {
	// CanInvalidate reports whether this encoder instance supports it.
	CanInvalidate() bool
	// LastSeq is the encoder's sequence number of the newest frame Encode
	// returned.
	LastSeq() int64
	// InvalidateFrom drops the frame with sequence number seq and all later
	// ones from the references.
	InvalidateFrom(seq int64) bool
}

func encodeVideo(v VideoFrame) []byte {
	buf := make([]byte, videoHeaderSize+len(v.Data))
	buf[0] = v.Codec
	if v.Key {
		buf[1] |= videoFlagKey
	}
	if v.Recovery {
		buf[1] |= videoFlagRecovery
	}
	binary.BigEndian.PutUint16(buf[2:], uint16(v.Width))
	binary.BigEndian.PutUint16(buf[4:], uint16(v.Height))
	copy(buf[videoHeaderSize:], v.Data)
	return buf
}

func decodeVideo(payload []byte) (VideoFrame, error) {
	if len(payload) < videoHeaderSize+1 {
		return VideoFrame{}, ErrProtocol
	}
	v := VideoFrame{
		Codec:    payload[0],
		Key:      payload[1]&videoFlagKey != 0,
		Recovery: payload[1]&videoFlagRecovery != 0,
		Width:    int(binary.BigEndian.Uint16(payload[2:])),
		Height:   int(binary.BigEndian.Uint16(payload[4:])),
		Data:     payload[videoHeaderSize:],
	}
	if v.Codec != CodecH264 && v.Codec != CodecH265 {
		return VideoFrame{}, fmt.Errorf("%w: 未知的视频编码 %d", ErrProtocol, v.Codec)
	}
	if v.Width <= 0 || v.Height <= 0 || v.Width > maxFrameDimension || v.Height > maxFrameDimension {
		return VideoFrame{}, fmt.Errorf("%w: 画面尺寸异常", ErrProtocol)
	}
	return v, nil
}

// CodecInfo is the payload of MsgCodecInfo.
type CodecInfo struct {
	Codec    byte
	Hardware bool
	Name     string
}

const maxCodecName = 200

func encodeCodecInfo(ci CodecInfo) []byte {
	name := ci.Name
	if len(name) > maxCodecName {
		name = name[:maxCodecName]
	}
	buf := make([]byte, 2+len(name))
	buf[0] = ci.Codec
	if ci.Hardware {
		buf[1] = 1
	}
	copy(buf[2:], name)
	return buf
}

func decodeCodecInfo(payload []byte) (CodecInfo, error) {
	if len(payload) < 2 {
		return CodecInfo{}, ErrProtocol
	}
	name := payload[2:]
	if len(name) > maxCodecName {
		name = name[:maxCodecName]
	}
	return CodecInfo{Codec: payload[0], Hardware: payload[1]&1 != 0, Name: string(name)}, nil
}

func hwLabel(hw bool) string {
	if hw {
		return "硬件"
	}
	return "软件"
}

// Video bitrate model (kbps for the "balanced" quality at each resolution),
// interpolated by pixel count. Twice RustDesk's base table since v1.13.1:
// at about 2 Mbps a 1080p page of text stays blurred for seconds after each
// change. The cap only matters while the picture changes; a still screen
// costs almost nothing. QoS still lowers it on slow links.
var videoBitrateTable = []struct {
	pixels int
	kbps   float64
}{
	{640 * 480, 800},
	{800 * 600, 1000},
	{1024 * 768, 1600},
	{1280 * 720, 2000},
	{1366 * 768, 2200},
	{1440 * 900, 2600},
	{1600 * 900, 3000},
	{1920 * 1080, 4146},
	{2048 * 1080, 4400},
	{2560 * 1440, 6000},
	{3440 * 1440, 8000},
	{3840 * 2160, 10000},
	{7680 * 4320, 24000},
}

const (
	videoMinKbps = 300
	videoMaxKbps = 50000
)

// videoBaseKbps is the balanced bitrate for a w x h picture.
func videoBaseKbps(w, h int) float64 {
	px := w * h
	if px <= 0 {
		return videoMinKbps
	}
	t := videoBitrateTable
	if px <= t[0].pixels {
		return t[0].kbps * float64(px) / float64(t[0].pixels)
	}
	for i := 1; i < len(t); i++ {
		if px <= t[i].pixels {
			a, b := t[i-1], t[i]
			f := float64(px-a.pixels) / float64(b.pixels-a.pixels)
			return a.kbps + f*(b.kbps-a.kbps)
		}
	}
	last := t[len(t)-1]
	return last.kbps * float64(px) / float64(last.pixels)
}

// videoQualityFactor scales the base bitrate per quality preset
// (0 fluent, 1 balanced, 2 sharp), like RustDesk's Low/Balanced/Best.
func videoQualityFactor(level int) float64 {
	switch level {
	case 0:
		return 0.5
	case 2:
		return 1.5
	default:
		return 1.0
	}
}

// videoBitrateKbps maps a picture size, the quality preset and the QoS
// ratio to the encoder's target bitrate.
func videoBitrateKbps(w, h, level int, ratio float64) int {
	k := int(videoBaseKbps(w, h)*videoQualityFactor(level)*ratio + 0.5)
	return qClamp(k, videoMinKbps, videoMaxKbps)
}

const (
	// Below this QoS ratio the video path also shrinks the picture, the
	// last resort once the bitrate alone cannot keep the queue short.
	videoShrinkRatio = 0.25
	videoWidthFloor  = 960
)

// videoEffective is the video counterpart of effective: it returns the
// capture width, the size ratio for the bitrate and the frame rate.
func (q *qosController) videoEffective(baseW, baseFPS, nativeW, level int) (int, float64, int) {
	if baseFPS < 1 {
		baseFPS = 1
	}
	if q == nil {
		return baseW, qosRatioMax, baseFPS
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.capFPS = baseFPS
	q.level = level
	if !q.enabled {
		return baseW, qosRatioMax, baseFPS
	}
	w := baseW
	if q.ratio < videoShrinkRatio {
		bw := baseW
		if bw == 0 {
			bw = nativeW
		}
		if bw > 0 {
			nw := int(float64(bw) * q.ratio / videoShrinkRatio)
			nw = nw / qosWidthStep * qosWidthStep
			if nw < videoWidthFloor {
				nw = videoWidthFloor
			}
			if nw < bw {
				w = nw
			}
		}
	}
	fps := baseFPS
	if q.fps > 0 && q.fps < fps {
		fps = q.fps
	}
	return w, q.ratio, fps
}
