//go:build !(cgo && opus)

package mxpyrdcore

import "mxpyrd/internal/audio"

// Built without libopus: no remote sound.
func opusCodec() audio.Codec { return nil }
