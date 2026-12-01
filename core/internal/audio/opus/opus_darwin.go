//go:build cgo && (ffmpeg || opus)

package opus

// macOS viewer: scripts/build-macos.sh builds a universal static libopus
// into <repo>/build/opus.

/*
#cgo darwin CFLAGS: -I${SRCDIR}/../../../../build/opus/include
#cgo darwin LDFLAGS: -L${SRCDIR}/../../../../build/opus/lib
*/
import "C"
