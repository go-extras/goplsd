//go:build !darwin

package watch

import "context"

func reserveScanRoots(context.Context, Options) (func(), error) { return nil, nil }
