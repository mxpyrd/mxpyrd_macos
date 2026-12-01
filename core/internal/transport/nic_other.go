//go:build !windows

package transport

// adapterInfo has no descriptions outside Windows; names decide.
func adapterInfo() map[int]nicInfo { return nil }
