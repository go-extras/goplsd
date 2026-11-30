//go:build !linux && !darwin

package watch

func parallelReuseSupported() bool {
	return false
}
