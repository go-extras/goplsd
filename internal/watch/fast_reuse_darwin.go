//go:build darwin

package watch

func parallelReuseSupported() bool {
	return true
}
