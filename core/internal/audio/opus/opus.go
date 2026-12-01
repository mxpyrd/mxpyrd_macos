//go:build cgo && (ffmpeg || opus)

// Package opus wraps libopus (linked statically from the FFmpeg build root,
// see scripts/build-ffmpeg.sh) as an audio.Codec: 48 kHz stereo, 20 ms
// frames, in-band FEC on, tuned for a lossy network.
package opus

/*
#cgo LDFLAGS: -lopus -lm
#include <opus/opus.h>
#include <stdlib.h>

static int lr_enc_ctl_int(OpusEncoder *e, int req, int v) {
	switch (req) {
	case 0: return opus_encoder_ctl(e, OPUS_SET_BITRATE(v));
	case 1: return opus_encoder_ctl(e, OPUS_SET_INBAND_FEC(v));
	case 2: return opus_encoder_ctl(e, OPUS_SET_PACKET_LOSS_PERC(v));
	case 3: return opus_encoder_ctl(e, OPUS_SET_COMPLEXITY(v));
	case 4: return opus_encoder_ctl(e, OPUS_SET_SIGNAL(v));
	case 5: return opus_encoder_ctl(e, OPUS_SET_VBR(v));
	}
	return -1;
}
*/
import "C"

import (
	"fmt"
	"unsafe"

	"mxpyrd/internal/audio"
)

// Codec is the libopus audio.Codec.
type Codec struct{}

func (Codec) Name() string { return "Opus" }

// Version is the libopus version string.
func Version() string { return C.GoString(C.opus_get_version_string()) }

type encoder struct{ e *C.OpusEncoder }

func (Codec) NewEncoder(kbps int) (audio.Encoder, error) {
	var errc C.int
	e := C.opus_encoder_create(audio.SampleRate, audio.Channels, C.OPUS_APPLICATION_AUDIO, &errc)
	if errc != C.OPUS_OK || e == nil {
		return nil, fmt.Errorf("opus_encoder_create: %s", C.GoString(C.opus_strerror(errc)))
	}
	enc := &encoder{e: e}
	enc.SetBitrate(kbps)
	C.lr_enc_ctl_int(e, 1, 1)  // in-band FEC
	C.lr_enc_ctl_int(e, 2, 10) // expect some loss, so FEC data is included
	C.lr_enc_ctl_int(e, 3, 8)
	C.lr_enc_ctl_int(e, 5, 1)
	return enc, nil
}

func (e *encoder) SetBitrate(kbps int) {
	if kbps < 6 {
		kbps = 6
	}
	C.lr_enc_ctl_int(e.e, 0, C.int(kbps*1000))
}

func (e *encoder) Encode(pcm []float32, out []byte) (int, error) {
	if len(pcm) < audio.FrameSamples*audio.Channels || len(out) == 0 {
		return 0, fmt.Errorf("opus encode: short buffer")
	}
	n := C.opus_encode_float(e.e, (*C.float)(unsafe.Pointer(&pcm[0])), audio.FrameSamples,
		(*C.uchar)(unsafe.Pointer(&out[0])), C.opus_int32(len(out)))
	if n < 0 {
		return 0, fmt.Errorf("opus_encode_float: %s", C.GoString(C.opus_strerror(n)))
	}
	return int(n), nil
}

func (e *encoder) Close() {
	if e.e != nil {
		C.opus_encoder_destroy(e.e)
		e.e = nil
	}
}

type decoder struct{ d *C.OpusDecoder }

func (Codec) NewDecoder() (audio.Decoder, error) {
	var errc C.int
	d := C.opus_decoder_create(audio.SampleRate, audio.Channels, &errc)
	if errc != C.OPUS_OK || d == nil {
		return nil, fmt.Errorf("opus_decoder_create: %s", C.GoString(C.opus_strerror(errc)))
	}
	return &decoder{d: d}, nil
}

func (d *decoder) Decode(pkt []byte, fec bool, pcm []float32) (int, error) {
	if len(pcm) < audio.FrameSamples*audio.Channels {
		return 0, fmt.Errorf("opus decode: short buffer")
	}
	var data *C.uchar
	if len(pkt) > 0 {
		data = (*C.uchar)(unsafe.Pointer(&pkt[0]))
	}
	f := C.int(0)
	if fec && len(pkt) > 0 {
		f = 1
	}
	n := C.opus_decode_float(d.d, data, C.opus_int32(len(pkt)), (*C.float)(unsafe.Pointer(&pcm[0])), audio.FrameSamples, f)
	if n < 0 {
		return 0, fmt.Errorf("opus_decode_float: %s", C.GoString(C.opus_strerror(n)))
	}
	return int(n), nil
}

func (d *decoder) Close() {
	if d.d != nil {
		C.opus_decoder_destroy(d.d)
		d.d = nil
	}
}
