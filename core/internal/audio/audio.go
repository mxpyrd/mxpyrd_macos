// Package audio is the remote sound pipeline of v1.19 (borrowed from RustDesk
// and Sunshine): the host captures what its default playback device plays
// (WASAPI loopback), converts it to 48 kHz stereo, cuts 20 ms frames, drops
// silence and encodes Opus with in-band FEC; the viewer keeps a 40-60 ms
// jitter buffer, decodes (using the next packet's FEC or concealment for a
// lost one) and plays through its own default device.
//
// The package is pure Go. The devices and the codec are plugged in through
// Backend: internal/platform/wasapi provides WASAPI capture / render and
// internal/audio/opus wraps libopus; tests use synthetic sources.
package audio

import (
	"encoding/binary"
	"errors"
	"math"
)

const (
	// SampleRate and Channels are the wire format.
	SampleRate = 48000
	Channels   = 2
	// FrameMs is the Opus frame length; FrameSamples the samples per
	// channel in one frame.
	FrameMs      = 20
	FrameSamples = SampleRate * FrameMs / 1000

	// Bitrates: direct paths (LAN, P2P) and through the relay.
	KbpsDirect = 64
	KbpsRelay  = 32

	// MaxPacket bounds one encoded frame (Opus at 64 kbps needs ~160 bytes).
	MaxPacket = 1276
)

// ErrNoDevice means there is no playback device, or the Windows Audio
// service is not running (Server 2012 R2 by default).
var ErrNoDevice = errors.New("没有可用的声音设备")

// SampleKind is the sample encoding of a device buffer.
type SampleKind int

const (
	Float32 SampleKind = iota
	Int16
	Int24 // packed, 3 bytes
	Int32
)

// Format describes a device's mix format.
type Format struct {
	Rate     int
	Channels int
	Kind     SampleKind
}

// BytesPerFrame is the size of one sample of all channels.
func (f Format) BytesPerFrame() int {
	b := 4
	switch f.Kind {
	case Int16:
		b = 2
	case Int24:
		b = 3
	}
	return b * f.Channels
}

func (f Format) valid() bool {
	return f.Rate >= 8000 && f.Rate <= 384000 && f.Channels >= 1 && f.Channels <= 32
}

// Capture is an open loopback capture of the default playback device. All
// methods are called from one goroutine (locked to its OS thread).
type Capture interface {
	Format() Format
	// Read returns what was captured since the last call: interleaved
	// samples in Format, possibly none. silent marks a buffer the system
	// flagged as silence (its content is to be treated as zeros).
	Read() (data []byte, frames int, silent bool, err error)
	// DeviceID identifies the device, to notice a change of the default.
	DeviceID() string
	Close()
}

// Render is an open shared-mode output on the default playback device.
type Render interface {
	Format() Format
	// BufferFrames is the device buffer size, Padding how much of it is
	// still queued.
	BufferFrames() int
	Padding() (int, error)
	// Write queues frames (interleaved, in Format); frames must fit.
	Write(data []byte, frames int) error
	Close()
}

// Encoder and Decoder are one Opus stream each (48 kHz stereo float).
type Encoder interface {
	// Encode compresses one frame (FrameSamples*Channels samples).
	Encode(pcm []float32, out []byte) (int, error)
	SetBitrate(kbps int)
	Close()
}

type Decoder interface {
	// Decode fills pcm (FrameSamples*Channels) and returns the samples per
	// channel. pkt nil conceals a lost frame; fec decodes the lost frame
	// before pkt from pkt's in-band FEC data.
	Decode(pkt []byte, fec bool, pcm []float32) (int, error)
	Close()
}

type Codec interface {
	Name() string
	NewEncoder(kbps int) (Encoder, error)
	NewDecoder() (Decoder, error)
}

// Backend bundles the platform's devices and the codec. Fields may be nil
// on a side that does not need them.
type Backend struct {
	OpenCapture func() (Capture, error)
	// DefaultID returns the ID of the current default playback device.
	DefaultID  func() (string, error)
	OpenRender func() (Render, error)
	// SetMute mutes / unmutes the default playback device and returns the
	// previous state (the host's 「远程时本机静音」).
	SetMute func(on bool) (prev bool, err error)
	Codec   Codec
	// LockThread runs at the start of the device goroutines (COM needs
	// the thread to stay put).
	LockThread func()
}

// Packet layout on the wire, the same over the stream and in datagrams:
//
//	[flags][seq u16][opus frame]
//
// seq counts sent packets (silence is not sent and does not count).
// flagMarker starts a new talk spurt after silence: the player rebuffers.
const (
	PacketHeader = 3
	flagMarker   = 1 << 0
)

// AppendPacket appends the header and frame to dst.
func AppendPacket(dst []byte, seq uint16, marker bool, frame []byte) []byte {
	var f byte
	if marker {
		f |= flagMarker
	}
	dst = append(dst, f, byte(seq>>8), byte(seq))
	return append(dst, frame...)
}

// ParsePacket splits a packet.
func ParsePacket(b []byte) (seq uint16, marker bool, frame []byte, ok bool) {
	if len(b) <= PacketHeader || len(b) > PacketHeader+MaxPacket {
		return 0, false, nil, false
	}
	return binary.BigEndian.Uint16(b[1:]), b[0]&flagMarker != 0, b[PacketHeader:], true
}

// peak returns the largest absolute sample.
func peak(pcm []float32) float32 {
	var m float32
	for _, v := range pcm {
		if v < 0 {
			v = -v
		}
		if v > m {
			m = v
		}
	}
	return m
}

// silenceThreshold is about -80 dBFS: below it a frame is not sent.
const silenceThreshold = 1e-4

// DBFS converts a linear level to dBFS (for logs and tests).
func DBFS(v float64) float64 {
	if v <= 0 {
		return -200
	}
	return 20 * math.Log10(v)
}
