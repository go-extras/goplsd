package userdaemon

import (
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestTaskOwnershipReportsMismatchedField(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	f := newFixtureManager(t)
	m := f.manager
	_, err := m.Install(t.Context())
	c.Assert(err, qt.IsNil)
	state, err := m.load()
	c.Assert(err, qt.IsNil)
	arguments := strings.Join([]string{windowsQuote("daemon"), windowsQuote("run"), windowsQuote("--install-dir"), windowsQuote(m.options.InstallDir)}, " ")
	definition := "<Task><RegistrationInfo><Description>" + xmlText("goplsd owned installation "+m.label()) + "</Description></RegistrationInfo><Principals><Principal><UserId>" + xmlText(state.Owner) + "</UserId><LogonType>InteractiveToken</LogonType><RunLevel>LeastPrivilege</RunLevel></Principal></Principals><Actions><Exec><Command>" + xmlText(m.binary(state.Active, "goplsd")) + "</Command><Arguments>" + xmlText(arguments) + "</Arguments></Exec></Actions></Task>"
	c.Assert(m.checkTask([]byte(definition), state), qt.IsNil)
	for _, field := range []string{"Description", "Command", "Arguments", "UserId", "LogonType", "RunLevel"} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			modified := strings.Replace(definition, "<"+field+">", "<"+field+">unrelated-secret-value", 1)
			c.Assert(m.checkTask([]byte(modified), state), qt.ErrorMatches, "scheduled task differs from the owned installation: "+field)
		})
	}
}
