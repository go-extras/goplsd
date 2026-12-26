//go:build !linux && !darwin && !windows

package hostusage

// PhysicalMemory returns zero, because the size is unknown here.
func PhysicalMemory() uint64 { return 0 }
