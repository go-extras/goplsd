//go:build darwin

package main

import (
	"os"
	"os/exec"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func processUsage() (usage, error) {
	var value unix.Rusage
	if err := unix.Getrusage(unix.RUSAGE_SELF, &value); err != nil {
		return usage{}, err
	}
	return usage{
		UserNanos:   timevalNanos(value.Utime.Sec, int64(value.Utime.Usec)),
		SystemNanos: timevalNanos(value.Stime.Sec, int64(value.Stime.Usec)),
	}, nil
}

func memorySample() (map[string]int64, error) {
	output, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(os.Getpid())).Output()
	if err != nil {
		return nil, err
	}
	value, err := strconv.ParseInt(strings.TrimSpace(string(output)), 10, 64)
	if err != nil {
		return nil, err
	}
	return map[string]int64{"rssBytes": value << 10}, nil
}

func evictStoreCache(string) (bool, error) {
	// F_NOCACHE controls subsequent I/O but does not establish that already
	// cached pages were evicted. Report the cell as unavailable rather than
	// labeling it cold.
	return false, nil
}
