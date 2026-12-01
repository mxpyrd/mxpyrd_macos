package mxpyrdcore

import (
	"errors"
	"fmt"

	"mxpyrd/internal/audio"
	"mxpyrd/internal/session"
)

// AudioOutput is the native sound output the app hands to SetAudioOutput
// (macOS: AVAudioEngine). Go decodes Opus, keeps the jitter buffer and
// writes 48 kHz stereo float32 (interleaved, little endian) into it.
type AudioOutput interface {
	// Open starts the output; returns "" on success, else the reason.
	Open() string
	// BufferFrames is the size of the native queue in frames.
	BufferFrames() int
	// Queued is how many frames are still waiting to be played.
	Queued() int
	// Write appends interleaved float32 stereo samples.
	Write(data []byte)
	Close()
}

// AudioSupported reports whether this build can play the remote sound
// (built with libopus).
func AudioSupported() bool { return opusCodec() != nil }

// SetAudioOutput sets the sound output; call before Connect. Without one
// (or in a build without libopus) the session never asks for sound.
func (s *Session) SetAudioOutput(o AudioOutput) {
	s.mu.Lock()
	s.audioOut = o
	s.mu.Unlock()
}

func (s *Session) audioBackend() *audio.Backend {
	s.mu.Lock()
	o := s.audioOut
	s.mu.Unlock()
	codec := opusCodec()
	if o == nil || codec == nil {
		return nil
	}
	return &audio.Backend{
		Codec: codec,
		OpenRender: func() (audio.Render, error) {
			if msg := o.Open(); msg != "" {
				return nil, errors.New(msg)
			}
			return &nativeRender{o: o}, nil
		},
	}
}

type nativeRender struct{ o AudioOutput }

func (r *nativeRender) Format() audio.Format {
	return audio.Format{Rate: audio.SampleRate, Channels: audio.Channels, Kind: audio.Float32}
}
func (r *nativeRender) BufferFrames() int           { return r.o.BufferFrames() }
func (r *nativeRender) Padding() (int, error)       { return r.o.Queued(), nil }
func (r *nativeRender) Write(b []byte, _ int) error { r.o.Write(b); return nil }
func (r *nativeRender) Close()                      { r.o.Close() }

// SetAudio turns the remote sound on or off (toolbar 「声音」, or the app
// muting tabs that are not in front).
func (s *Session) SetAudio(on bool) {
	s.mu.Lock()
	s.audioWant = on
	c := s.client
	s.mu.Unlock()
	if c != nil {
		c.SetAudioEnabled(on)
	}
}

// AudioText is a short status of the remote sound for the toolbar tooltip.
func (s *Session) AudioText() string {
	c := s.c()
	if c == nil {
		return ""
	}
	st := c.AudioStatus()
	switch {
	case !st.Supported:
		return "此版本不支持声音"
	case !st.Enabled:
		return "声音：关"
	case !st.LocalDevice && st.State == session.AudioOn:
		return "本机没有可用的播放设备"
	case !st.Answered:
		return "对方版本不支持声音（需要电脑端 v1.19 及以上）"
	}
	switch st.State {
	case session.AudioOn:
		t := fmt.Sprintf("声音：开（Opus %d kbps", st.Kbps)
		if st.UDP {
			t += " UDP"
		}
		return t + fmt.Sprintf("，缓冲 %d ms）", st.Player.BufferMs)
	case session.AudioStarting:
		return "声音：正在打开对方声音设备…"
	case session.AudioDenied:
		return "对方不允许传声音"
	case session.AudioNoDevice:
		return "对方没有声音设备"
	case session.AudioUnsupported:
		return "对方不支持传声音"
	}
	return "声音：开"
}
