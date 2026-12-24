package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestDocumentedClientCommandsMatchParser(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	// #nosec G304 -- Reads a repository-owned executable documentation fixture.
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "examples", "clients.json"))
	c.Assert(err, qt.IsNil)
	var clients map[string]struct {
		Command string   `json:"command"`
		Args    []string `json:"args"`
	}
	c.Assert(json.Unmarshal(data, &clients), qt.IsNil)
	c.Assert(clients, qt.HasLen, 6)
	for name, client := range clients {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			c.Assert(client.Command, qt.Not(qt.Equals), "")
			c.Assert(len(client.Args) >= 2, qt.IsTrue)
			_, err := parse(client.Args[0], client.Args[1:])
			c.Assert(err, qt.IsNil)
			c.Assert(usage, qt.Contains, client.Args[0])
			c.Assert(commandHelp[client.Args[0]].about, qt.Not(qt.Equals), "")
		})
	}
}

// Each flag has to be in the help of at least one command, and the help must
// not name a flag that does not exist.
func TestCommandHelpNamesAllFlags(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	named := map[string]bool{"runtime-dir": true}
	for operation, help := range commandHelp {
		_, err := parse(operation, []string{"--help"})
		c.Assert(err, qt.ErrorMatches, "flag: help requested", qt.Commentf(operation))
		for name := range strings.FieldsSeq(help.flags) {
			named[name] = true
		}
	}
	// #nosec G304 -- Reads a source file of this package.
	source, err := os.ReadFile("cli.go")
	c.Assert(err, qt.IsNil)
	for _, match := range regexp.MustCompile(`fs\.\w+Var\(&opt\.\w+, "([^"]+)"`).FindAllStringSubmatch(string(source), -1) {
		c.Assert(named[match[1]], qt.IsTrue, qt.Commentf(match[1]))
	}
}
