//go:build !linux && !darwin

package watch

import "io/fs"

func sameDirectRoot(string, fs.FileInfo) (bool, bool) { return false, false }
