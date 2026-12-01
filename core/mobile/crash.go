package mxpyrdcore

import (
	"os"
	"runtime/debug"
	"sync"
)

var (
	crashMu   sync.Mutex
	crashFile *os.File
)

// SetCrashFile makes a fatal Go panic write its report to path (appended)
// so the app can show it after the next start. Call once at startup.
func SetCrashFile(path string) error {
	crashMu.Lock()
	defer crashMu.Unlock()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if err := debug.SetCrashOutput(f, debug.CrashOptions{}); err != nil {
		_ = f.Close()
		return err
	}
	if crashFile != nil {
		_ = crashFile.Close()
	}
	crashFile = f
	return nil
}
