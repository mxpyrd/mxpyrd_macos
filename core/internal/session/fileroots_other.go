//go:build !windows

package session

// listRoots returns the file system root.
func listRoots() []FileEntry {
	return []FileEntry{{Name: "/", Dir: true, Drive: true}}
}

// PathSep is the separator of this computer's paths.
const PathSep = "/"
