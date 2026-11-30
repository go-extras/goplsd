//go:build !linux

package watch

func newChangeSource(Options) (ChangeSource, error) {
	return nil, ErrChangeSourceUnavailable
}
