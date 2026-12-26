//go:build !linux

package engine

import "golang.org/x/tools/gopls/goplsdengine"

func enableSourceVerification(*goplsdengine.Engine) {}
