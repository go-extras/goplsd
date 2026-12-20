//go:build darwin

// This file is for the disposable macOS diagnostic branch only.
package main

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"
)

func init() {
	if len(os.Args) < 2 || os.Args[1] != "serve" {
		return
	}
	f, err := os.CreateTemp("/tmp", "admission524-*.txt")
	if err != nil {
		return
	}
	go func() {
		defer f.Close()
		start := time.Now()
		for range 64 {
			time.Sleep(4 * time.Second)
			ns, _ := runtime.GoroutineProfile(nil)
			if ns > 32768 {
				return
			}
			pcs := make([]runtime.StackRecord, ns+256)
			n, ok := runtime.GoroutineProfile(pcs)
			if !ok {
				continue
			}
			counts := make(map[string]int)
			for i := range pcs[:n] {
				it := runtime.CallersFrames(pcs[i].Stack())
				var steps []string
				for {
					frame, more := it.Next()
					fn := frame.Function
					if len(steps) < 5 && (strings.HasPrefix(fn, "github.com/go-extras/goplsd/") || strings.HasPrefix(fn, "golang.org/x/tools/") || strings.HasPrefix(fn, "os/exec.") || strings.HasPrefix(fn, "go/types.")) {
						fn = strings.TrimPrefix(strings.TrimPrefix(fn, "github.com/go-extras/goplsd/internal/"), "golang.org/x/tools/gopls/internal/")
						steps = append(steps, fmt.Sprintf("%s:%d", fn, frame.Line))
					}
					if !more {
						break
					}
				}
				if len(steps) > 0 {
					counts[strings.Join(steps, "/")]++
				}
			}
			fmt.Fprintln(f, "at", roundSeconds(start), "goroutines", n)
			for chain, c := range counts {
				if strings.Contains(chain, "/init.func") {
					continue
				}
				fmt.Fprintln(f, c, chain)
			}
		}
	}()
}
func roundSeconds(start time.Time) int64 { return int64(time.Since(start) / time.Second) }
