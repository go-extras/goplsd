//go:build !darwin

package watch

import "os"

type shallowDirectoryState struct{}

func observeShallowDirectory(rootBinding) (shallowDirectoryState, bool) {
	return shallowDirectoryState{}, false
}

func shallowDirectoryFilesystem(*os.Root) bool { return false }

func sameShallowDirectoryGeneration(rootBinding, shallowDirectoryState) bool { return false }
