package main

import "time"

type usage struct {
	UserNanos, SystemNanos int64
}

func elapsedNanos(value time.Duration) int64 { return value.Nanoseconds() }

func timevalNanos(seconds, microseconds int64) int64 {
	return seconds*int64(time.Second) + microseconds*int64(time.Microsecond)
}
