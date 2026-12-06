//go:build !darwin

package userdaemon

import "os"

func copyDownloadQuarantine(_, _ *os.File) error { return nil }
