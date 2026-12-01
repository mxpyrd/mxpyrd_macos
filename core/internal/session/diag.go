package session

import (
	"runtime"
	"sync"
	"time"
)

// StackDump, when set, receives a dump of every goroutine's stack together
// with the reason it was taken. The UI writes it next to the run log. It is
// used to diagnose stalls (a session that stops receiving data) that leave
// no crash behind.
var StackDump func(reason string, stacks []byte)

var dumpMu sync.Mutex
var lastDump time.Time

// dumpStacks calls StackDump at most once every 30 seconds.
func dumpStacks(reason string) {
	if StackDump == nil {
		return
	}
	dumpMu.Lock()
	if time.Since(lastDump) < 30*time.Second {
		dumpMu.Unlock()
		return
	}
	lastDump = time.Now()
	dumpMu.Unlock()
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	StackDump(reason, buf[:n])
}
