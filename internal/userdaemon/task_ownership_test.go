package userdaemon

import (
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestTaskOwnershipReportsMismatchedField(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	m, state, definition := taskOwnershipFixture(t)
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

func TestTaskOwnershipRejectsAdditionalAction(t *testing.T) {
	t.Parallel()
	m, state, definition := taskOwnershipFixture(t)
	for _, test := range []struct {
		name, before, after, field string
	}{
		{"extra Exec", `<Actions Context="Owner">`, `<Actions Context="Owner"><Exec><Command>foreign.exe</Command></Exec>`, "Actions"},
		{"extra action kind", `<Actions Context="Owner">`, `<Actions Context="Owner"><ComHandler><ClassId>foreign</ClassId></ComHandler>`, "Actions"},
		{"other action kind", `<Exec>`, `<SendEmail/> <Exec>`, "Actions"},
		{"extra action container", `</Actions>`, `</Actions><Actions Context="Owner"><Exec><Command>foreign.exe</Command></Exec></Actions>`, "Actions"},
		{"extra Principal", `<Principals>`, `<Principals><Principal id="Other"><UserId>foreign</UserId></Principal>`, "Principals"},
		{"extra principal container", `</Principals>`, `</Principals><Principals><Principal id="Other"><UserId>foreign</UserId></Principal></Principals>`, "Principals"},
		{"wrong Context", `Context="Owner"`, `Context="Other"`, "Context"},
		{"missing Context", `Context="Owner"`, ``, "Context"},
		{"missing principal ID", `id="Owner"`, ``, "Context"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			modified := strings.Replace(definition, test.before, test.after, 1)
			c.Assert(m.checkTask([]byte(modified), state), qt.ErrorMatches, "scheduled task differs from the owned installation: "+test.field)
		})
	}
}

func taskOwnershipFixture(t *testing.T) (*Manager, installation, string) {
	t.Helper()
	c := qt.New(t)
	f := newFixtureManager(t)
	m := f.manager
	_, err := m.Install(t.Context())
	c.Assert(err, qt.IsNil)
	state, err := m.load()
	c.Assert(err, qt.IsNil)
	arguments := strings.Join([]string{windowsQuote("daemon"), windowsQuote("run"), windowsQuote("--install-dir"), windowsQuote(m.options.InstallDir)}, " ")
	definition := "<Task><RegistrationInfo><Description>" + xmlText("goplsd owned installation "+m.label()) + "</Description></RegistrationInfo><Principals><Principal id=\"Owner\"><UserId>" + xmlText(state.Owner) + "</UserId><LogonType>InteractiveToken</LogonType><RunLevel>LeastPrivilege</RunLevel></Principal></Principals><Actions Context=\"Owner\"><Exec><Command>" + xmlText(m.binary(state.Active, "goplsd")) + "</Command><Arguments>" + xmlText(arguments) + "</Arguments></Exec></Actions></Task>"
	return m, state, definition
}
