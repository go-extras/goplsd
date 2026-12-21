package workspace

import (
	"bytes"
	"os"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestModuleDiagnosticBudget(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	const base = 8 << 10
	c.Assert(diagnosticLimit([]string{"list", "./..."}), qt.Equals, base)
	c.Assert(diagnosticLimit([]string{"list", "-m", "-json", "all"}), qt.Equals, base)
	c.Assert(diagnosticLimit([]string{"list", "-m", "a.b/...", "c.d/..."}), qt.Equals, base+2*(64+len("a.b/...")))
	c.Assert(diagnosticLimit([]string{"list", "-m", strings.Repeat("x", 1<<20) + "/..."}), qt.Equals, base+(128<<10))
}

func TestCommandPipeCollectionEnforcesBothOutputBudgets(t *testing.T) {
	t.Parallel()
	for _, output := range []string{"stdout", "stderr", "small"} {
		t.Run(output, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			executable, err := os.Executable()
			c.Assert(err, qt.IsNil)
			data, err := runCommand(t.Context(), executable, t.TempDir(), append(os.Environ(), "GOPLSD_OUTPUT_HELPER="+output), []string{"-test.run=^TestCommandOutputHelper$"})
			if output == "small" {
				c.Assert(err, qt.IsNil)
				c.Assert(string(data), qt.Equals, "bounded output")
			} else {
				c.Assert(err, qt.IsNotNil)
				c.Assert(data, qt.HasLen, 0)
			}
		})
	}
}

func TestCommandOutputHelper(t *testing.T) {
	output := os.Getenv("GOPLSD_OUTPUT_HELPER")
	if output == "" {
		t.Skip("subprocess helper")
	}
	file := os.Stdout
	data := bytes.Repeat([]byte{'x'}, commandLimit+1)
	switch output {
	case "stderr":
		file, data = os.Stderr, data[:8193]
	case "small":
		data = []byte("bounded output")
	}
	if _, err := file.Write(data); err != nil {
		os.Exit(2)
	}
	os.Exit(0)
}
