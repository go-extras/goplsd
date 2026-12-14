//go:build !linux

package safefs

// IsDirectPath leaves path resolution to the portable implementation.
func IsDirectPath(string) bool { return false }
