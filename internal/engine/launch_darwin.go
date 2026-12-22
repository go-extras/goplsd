package engine

import (
	"golang.org/x/tools/gopls/goplsdengine"

	"github.com/go-extras/goplsd/internal/golaunch"
)

//nolint:gochecknoinits // The engine must use this starter before its first Go command.
func init() {
	goplsdengine.SetGoCommandStarter(golaunch.Start)
}
