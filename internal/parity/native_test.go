package parity

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
)

func baselineAPICommand(t *testing.T, ctx context.Context, backend string) *exec.Cmd {
	t.Helper()
	command := exec.CommandContext(ctx, backend, "api-json") // #nosec G204 G702 -- the test runs the backend that the developer selected.
	home := t.TempDir()
	command.Dir = t.TempDir()
	command.Env = append(os.Environ(), "HOME="+home, "XDG_CONFIG_HOME="+home, "USERPROFILE="+home,
		"APPDATA="+home, "GOFLAGS=", "GOENV=off", "GOTOOLCHAIN=local")

	// The telemetry monitor can outlive api-json and race temporary home cleanup.
	// Go reads its mode from the configuration directory even with GOTELEMETRY=off.
	disable := exec.CommandContext(ctx, "go", "telemetry", "off")
	disable.Dir, disable.Env = command.Dir, command.Env
	output, err := disable.CombinedOutput()
	qt.New(t).Assert(err, qt.IsNil, qt.Commentf("go telemetry off: %s", output))
	return command
}

func TestBaselineAPIProbeDisablesTelemetryInItsOwnHome(t *testing.T) {
	c := qt.New(t)
	parent := t.TempDir()
	for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "USERPROFILE", "APPDATA"} {
		t.Setenv(name, parent)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	probe := baselineAPICommand(t, ctx, "gopls")
	mode := exec.CommandContext(ctx, "go", "telemetry")
	mode.Dir, mode.Env = probe.Dir, probe.Env
	output, err := mode.Output()
	c.Assert(err, qt.IsNil)
	c.Assert(strings.TrimSpace(string(output)), qt.Equals, "off")
	entries, err := os.ReadDir(parent)
	c.Assert(err, qt.IsNil)
	c.Assert(entries, qt.HasLen, 0)
}

// The reduced api-json fixture is what the qualified backend reports. The
// initialize capabilities are compared through goplsd by
// TestNativeSharedEngineBaseline in internal/service.
func TestNativeBaselineAPIMatchesTheBackend(t *testing.T) {
	backend := os.Getenv("GOPLSD_TEST_PRIVATE_GOPLS")
	if backend == "" {
		t.Skip("native private backend not selected")
	}
	c := qt.New(t)
	contract := load(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	command := baselineAPICommand(t, ctx, backend)
	output, err := command.Output()
	c.Assert(err, qt.IsNil)
	var api struct {
		Options struct {
			User []struct {
				Name, Type, Default, Status, Hierarchy, DeprecationMessage string
			}
		}
		Analyzers []struct {
			Name    string
			Default bool
		}
		Lenses []struct {
			Lens, FileType, Status string
			Default                bool
		}
		Hints []struct {
			Name, Status string
			Default      bool
		}
	}
	c.Assert(json.Unmarshal(output, &api), qt.IsNil)
	var options, analyzers, lenses, hints []map[string]any
	for _, option := range api.Options.User {
		options = append(options, map[string]any{"name": option.Name, "type": option.Type,
			"default": option.Default, "status": option.Status, "hierarchy": option.Hierarchy, "deprecated": option.DeprecationMessage != ""})
	}
	for _, analyzer := range api.Analyzers {
		analyzers = append(analyzers, map[string]any{"name": analyzer.Name, "default": analyzer.Default})
	}
	for _, lens := range api.Lenses {
		lenses = append(lenses, map[string]any{"lens": lens.Lens, "fileType": lens.FileType, "default": lens.Default, "status": lens.Status})
	}
	for _, hint := range api.Hints {
		hints = append(hints, map[string]any{"name": hint.Name, "default": hint.Default, "status": hint.Status})
	}
	got, err := json.Marshal(map[string]any{"options": options, "analyzers": analyzers, "lenses": lenses, "hints": hints})
	c.Assert(err, qt.IsNil)
	want, err := Fixture(contract.Baseline.API)
	c.Assert(err, qt.IsNil)
	c.Assert(string(got), qt.JSONEquals, json.RawMessage(want))
}
