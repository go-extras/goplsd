//go:build !linux && !darwin

package main

func processUsage() (usage, error)            { return usage{}, nil }
func memorySample() (map[string]int64, error) { return map[string]int64{}, nil }
func evictStoreCache(string) (bool, error)    { return false, nil }
