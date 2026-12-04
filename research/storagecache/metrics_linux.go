//go:build linux

package main

import (
	"bufio"
	"os"
	"path/filepath"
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
		UserNanos:   timevalNanos(value.Utime.Sec, value.Utime.Usec),
		SystemNanos: timevalNanos(value.Stime.Sec, value.Stime.Usec),
	}, nil
}

func memorySample() (map[string]int64, error) {
	file, err := os.Open("/proc/self/smaps_rollup")
	if err != nil {
		return nil, err
	}
	defer file.Close()
	result := make(map[string]int64)
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) != 3 || fields[2] != "kB" {
			continue
		}
		value, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			return nil, err
		}
		switch fields[0] {
		case "Pss:":
			result["pssBytes"] = value << 10
		case "Rss:":
			result["rssBytes"] = value << 10
		case "Private_Clean:", "Private_Dirty:":
			result["ussBytes"] += value << 10
		}
	}
	return result, scanner.Err()
}

func evictStoreCache(root string) (bool, error) {
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		file, err := os.Open(path) // #nosec G304 -- path is inside the owned benchmark store.
		if err != nil {
			return err
		}
		adviseErr := unix.Fadvise(int(file.Fd()), 0, 0, unix.FADV_DONTNEED)
		return errorsJoin(adviseErr, file.Close())
	})
	return err == nil, err
}
