//go:build !linux && !darwin && !windows

package hostusage

func current() Current { return Current{} }

func process(int) Process { return Process{} }

func childPIDs(int) ([]int, bool) { return nil, false }

func fileTable() (open, maximum *uint64) { return nil, nil }

func exited(int) bool { return true }
