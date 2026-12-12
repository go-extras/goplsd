package editor

import (
	"encoding/json"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/parity"
)

// The effect policy admits exactly the commands and apply_fix fixes that the
// frozen shared-engine contract records as admitted.
func TestCommandPolicyMatchesTheSharedEngineContract(t *testing.T) {
	c := qt.New(t)
	frozen, err := parity.Load()
	c.Assert(err, qt.IsNil)
	for _, command := range frozen.Commands {
		c.Assert(safeCommand(command.Command), qt.Equals, command.Admitted, qt.Commentf("%s", command.Command))
	}
	for _, fix := range frozen.Fixes {
		argument, err := json.Marshal(map[string]string{"Fix": fix.Fix})
		c.Assert(err, qt.IsNil)
		admitted := safeInvocation(commandInvocation{Command: "gopls.apply_fix", Arguments: []json.RawMessage{argument}})
		c.Assert(admitted, qt.Equals, fix.Admitted, qt.Commentf("%s", fix.Fix))
	}
}
