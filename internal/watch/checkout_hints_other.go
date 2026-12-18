//go:build !linux && !darwin && !windows

package watch

import (
	"context"
	"errors"
)

func openCheckoutHints(context.Context, hintScope, Snapshot, int) (CheckoutHints, error) {
	return nil, errors.New("checkout change hints unavailable on this platform")
}
