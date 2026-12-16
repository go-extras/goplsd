package engine

import (
	"golang.org/x/tools/gopls/goplsdengine"

	"github.com/go-extras/goplsd/internal/golaunch"
)

func init() {
	goplsdengine.SetGoCommandStarter(golaunch.Start)
}
