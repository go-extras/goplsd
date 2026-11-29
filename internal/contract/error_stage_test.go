package contract

import (
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestAdapterErrorStageIsCopiedAndValidated(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	original := NewError(CodeUnsupportedBackend, Identity{}, nil)
	labeled := original.AtStage(StageInitializing)
	c.Assert(labeled.Data().Stage, qt.Equals, StageInitializing)
	c.Assert(original.Data().Stage, qt.Equals, Stage(""))
	c.Assert(labeled.AtStage(Stage("credential=secret")).Data().Stage, qt.Equals, Stage(""))
	c.Assert(labeled.Data().Stage, qt.Equals, StageInitializing)
}
