//go:build linux

package watch

func parallelReuseSupported() bool {
	return linuxContentReuseSupported()
}
