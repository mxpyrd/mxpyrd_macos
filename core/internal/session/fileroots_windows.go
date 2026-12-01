//go:build windows

package session

import "syscall"

var procGetLogicalDrives = syscall.NewLazyDLL("kernel32.dll").NewProc("GetLogicalDrives")

// listRoots returns the drive letters present on this computer.
func listRoots() []FileEntry {
	mask, _, _ := procGetLogicalDrives.Call()
	var out []FileEntry
	for i := 0; i < 26; i++ {
		if mask&(1<<uint(i)) != 0 {
			out = append(out, FileEntry{Name: string(rune('A'+i)) + ":\\", Dir: true, Drive: true})
		}
	}
	return out
}

// PathSep is the separator of this computer's paths.
const PathSep = "\\"
