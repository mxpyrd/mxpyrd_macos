//go:build cgo && opus

package mxpyrdcore

import (
	"mxpyrd/internal/audio"
	"mxpyrd/internal/audio/opus"
)

func opusCodec() audio.Codec { return opus.Codec{} }
