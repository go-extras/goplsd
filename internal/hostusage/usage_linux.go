package hostusage

import (
	"bytes"
	"os"
	"strconv"
	"strings"
)

// USER_HZ has been 100 on every architecture Go supports.
const millisPerTick = 10

func process(pid int) Process {
	result := Process{MemoryKind: MemoryResident}
	directory := "/proc/" + strconv.Itoa(pid)
	// #nosec G304 -- a kernel counter of the calling process or an owned child.
	if stat, err := os.ReadFile(directory + "/stat"); err == nil {
		result.CPUMillis = statCPU(stat)
	}
	// #nosec G304 -- a kernel counter of the calling process or an owned child.
	if status, err := os.ReadFile(directory + "/status"); err == nil {
		result.MemoryBytes = statusBytes(status, "VmRSS:")
		result.PeakMemoryBytes = statusBytes(status, "VmHWM:")
	}
	result.OpenFiles = descriptors(directory + "/fd")
	return result
}

// statCPU reads utime and stime. The command name before them can contain
// spaces and parentheses, so fields count from the last closing one.
func statCPU(stat []byte) *uint64 {
	_, rest, found := bytes.CutLast(stat, []byte(")"))
	if !found {
		return nil
	}
	fields := strings.Fields(string(rest))
	const user, system = 11, 12
	if len(fields) <= system {
		return nil
	}
	utime, err := strconv.ParseUint(fields[user], 10, 64)
	if err != nil {
		return nil
	}
	stime, err := strconv.ParseUint(fields[system], 10, 64)
	if err != nil {
		return nil
	}
	return new((utime + stime) * millisPerTick)
}

func statusBytes(status []byte, name string) *uint64 {
	for line := range strings.Lines(string(status)) {
		value, ok := strings.CutPrefix(line, name)
		if !ok {
			continue
		}
		kib, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(value), " kB"), 10, 64)
		if err != nil {
			return nil
		}
		return new(kib << 10)
	}
	return nil
}

// descriptors uses the directory's size, which counts open descriptors since
// Linux 6.2. Older kernels report zero there and need a listing.
func descriptors(directory string) *uint64 {
	if info, err := os.Stat(directory); err == nil && info.Size() > 0 {
		// #nosec G115 -- the size is positive.
		return new(uint64(info.Size()))
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil
	}
	return new(uint64(len(entries)))
}

func childPIDs(parent int) ([]int, bool) {
	tasks := "/proc/" + strconv.Itoa(parent) + "/task"
	threads, err := os.ReadDir(tasks)
	if err != nil {
		return nil, false
	}
	var result []int
	readable := false
	for _, thread := range threads {
		// #nosec G304 -- a kernel list for a thread of the calling process.
		list, err := os.ReadFile(tasks + "/" + thread.Name() + "/children")
		if err != nil {
			continue
		}
		readable = true
		for field := range strings.FieldsSeq(string(list)) {
			if pid, err := strconv.Atoi(field); err == nil {
				result = append(result, pid)
			}
		}
	}
	return result, readable
}

func fileTable() (open, maximum *uint64) {
	data, err := os.ReadFile("/proc/sys/fs/file-nr")
	if err != nil {
		return nil, nil
	}
	fields := strings.Fields(string(data))
	if len(fields) != 3 {
		return nil, nil
	}
	allocated, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil {
		return nil, nil
	}
	free, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil || free > allocated {
		return nil, nil
	}
	open = new(allocated - free)
	// An unlimited table is reported as the largest signed integer.
	if limit, err := strconv.ParseUint(fields[2], 10, 64); err == nil && limit < 1<<62 {
		maximum = new(limit)
	}
	return open, maximum
}
