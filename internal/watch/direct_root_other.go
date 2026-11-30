//go:build !linux

package watch

import "io/fs"

func sameDirectRoot(string, fs.FileInfo) (bool, bool) { return false, false }
