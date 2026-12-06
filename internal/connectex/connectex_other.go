//go:build !windows

package connectex

// Clear does nothing outside Windows.
func Clear() error { return nil }
