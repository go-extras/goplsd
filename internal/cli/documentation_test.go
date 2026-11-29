package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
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
	c.Assert(clients, qt.HasLen, 5)
	for name, client := range clients {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			c.Assert(client.Command, qt.Not(qt.Equals), "")
			c.Assert(len(client.Args) >= 2, qt.IsTrue)
			c.Assert(known(client.Args[0]), qt.IsTrue)
			_, err := parse(client.Args[0], client.Args[1:])
			c.Assert(err, qt.IsNil)
			c.Assert(usage, qt.Contains, client.Args[0])
		})
	}
}
