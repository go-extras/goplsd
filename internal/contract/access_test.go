package contract_test

import (
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
)

func TestAccessErrorSaysWhatTheUserHasToDo(t *testing.T) {
	t.Parallel()
	const directory = "/Volumes/cache. Ask the user to"
	for _, test := range []struct {
		name           string
		problem        contract.AccessProblem
		macOS          bool
		code           contract.Code
		reason, action string
	}{
		{"unanswered", contract.AccessWaiting, true, contract.CodeNotReady, " until the user allows it in macOS", "answer the macOS dialog .*Files and Folders"},
		{"refused", contract.AccessRefused, true, contract.CodePermissionDenied, ", because macOS does not allow it", "allow it for goplsd in .*daemon start`"},
		{"mode", contract.AccessForbidden, true, contract.CodePermissionDenied, ", because its permissions do not allow it", "change the permissions .*"},
		{"silent volume", contract.AccessWaiting, false, contract.CodeNotReady, ", because it does not answer", "check that the volume .*"},
		{"other policy", contract.AccessRefused, false, contract.CodePermissionDenied, ", because its permissions do not allow it", "change the permissions .*"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			failure := contract.NewAccessError(test.problem, directory, test.macOS).Data()
			c.Assert(failure.Code, qt.Equals, test.code)
			reason, action, ok := failure.BlockedAccess()
			c.Assert(ok, qt.IsTrue)
			c.Assert(reason, qt.Equals, "goplsd cannot read "+directory+test.reason)
			c.Assert(action, qt.Matches, test.action)
			c.Assert(failure.Message, qt.Equals, reason+". Ask the user to "+action+". Then repeat the call.")

			reason, action, ok = failure.WithoutPaths().BlockedAccess()
			c.Assert(ok, qt.IsTrue)
			c.Assert(reason, qt.Equals, "goplsd cannot read a directory that it needs"+test.reason)
			c.Assert(action, qt.Matches, test.action)
		})
	}
	c := qt.New(t)
	_, _, ok := contract.NewError(contract.CodeNotReady, contract.Identity{}, nil).Data().BlockedAccess()
	c.Assert(ok, qt.IsFalse)
}
