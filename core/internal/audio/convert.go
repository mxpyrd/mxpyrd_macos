package audio

import (
	"encoding/binary"
	"math"
)

// toStereo converts interleaved device samples to interleaved stereo float32
// (appended to dst). Mono is duplicated; for more channels front left /
// right are kept and the centre (third channel of 5.1 / 7.1 layouts) is
// mixed in at -3 dB.
func toStereo(dst []float32, f Format, data []byte, frames int, silent bool) []float32 {
	if silent {
		for i := 0; i < frames; i++ {
			dst = append(dst, 0, 0)
		}
		return dst
	}
	bpf := f.BytesPerFrame()
	if frames*bpf > len(data) {
		frames = len(data) / bpf
	}
	bps := bpf / f.Channels
	sample := func(off int) float32 {
		switch f.Kind {
		case Int16:
			return float32(int16(binary.LittleEndian.Uint16(data[off:]))) / 32768
		case Int24:
			v := int32(uint32(data[off])<<8|uint32(data[off+1])<<16|uint32(data[off+2])<<24) >> 8
			return float32(v) / 8388608
		case Int32:
			return float32(int32(binary.LittleEndian.Uint32(data[off:]))) / 2147483648
		default:
			return math.Float32frombits(binary.LittleEndian.Uint32(data[off:]))
		}
	}
	for i := 0; i < frames; i++ {
		base := i * bpf
		l := sample(base)
		r := l
		if f.Channels >= 2 {
			r = sample(base + bps)
		}
		if f.Channels >= 5 {
			c := sample(base+2*bps) * 0.7071
			l += c
			r += c
		}
		dst = append(dst, clamp1(l), clamp1(r))
	}
	return dst
}

func clamp1(v float32) float32 {
	if v > 1 {
		return 1
	}
	if v < -1 {
		return -1
	}
	if v != v { // NaN
		return 0
	}
	return v
}

// fromStereo converts interleaved stereo float32 to the device format
// (appended to dst). Extra channels get silence, mono gets the average.
func fromStereo(dst []byte, f Format, pcm []float32) []byte {
	frames := len(pcm) / 2
	put := func(v float32) {
		v = clamp1(v)
		switch f.Kind {
		case Int16:
			dst = binary.LittleEndian.AppendUint16(dst, uint16(int16(v*32767)))
		case Int24:
			x := int32(v * 8388607)
			dst = append(dst, byte(x), byte(x>>8), byte(x>>16))
		case Int32:
			dst = binary.LittleEndian.AppendUint32(dst, uint32(int32(float64(v)*2147483647)))
		default:
			dst = binary.LittleEndian.AppendUint32(dst, math.Float32bits(v))
		}
	}
	for i := 0; i < frames; i++ {
		l, r := pcm[2*i], pcm[2*i+1]
		if f.Channels == 1 {
			put((l + r) / 2)
			continue
		}
		put(l)
		put(r)
		for c := 2; c < f.Channels; c++ {
			put(0)
		}
	}
	return dst
}

// resampler converts interleaved stereo between two rates with linear
// interpolation, keeping its position across calls.
type resampler struct {
	in, out int
	step    float64
	pos     float64 // position of the next output sample, relative to last
	last    [2]float32
	primed  bool
}

func newResampler(in, out int) *resampler {
	return &resampler{in: in, out: out, step: float64(in) / float64(out)}
}

// process appends the resampled pcm to dst.
func (r *resampler) process(dst, pcm []float32) []float32 {
	if r.in == r.out {
		return append(dst, pcm...)
	}
	n := len(pcm) / 2
	if n == 0 {
		return dst
	}
	if !r.primed {
		r.last = [2]float32{pcm[0], pcm[1]}
		r.primed = true
		r.pos = 1 // sample 0 of pcm is "last"; start right on it
	}
	// Index -1 is r.last, 0..n-1 are pcm; r.pos counts from r.last.
	at := func(i, ch int) float32 {
		if i < 0 {
			return r.last[ch]
		}
		return pcm[2*i+ch]
	}
	t := r.pos
	for t <= float64(n) {
		i := int(t) - 1 // left neighbour, -1 = last
		frac := float32(t - math.Floor(t))
		for ch := 0; ch < 2; ch++ {
			a := at(i, ch)
			b := a
			if i+1 < n {
				b = at(i+1, ch)
			}
			dst = append(dst, a+(b-a)*frac)
		}
		t += r.step
	}
	r.pos = t - float64(n)
	r.last = [2]float32{pcm[2*(n-1)], pcm[2*(n-1)+1]}
	return dst
}
