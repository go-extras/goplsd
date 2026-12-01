//go:build !linux

package watch

import "context"

func newChangeSource(context.Context, Options) (ChangeSource, error) {
	return nil, ErrChangeSourceUnavailable
}
