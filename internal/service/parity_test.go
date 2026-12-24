package service

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/parity"
)

// The frozen contract and the Hybrid catalog, its defaults, the indexed
// tool names and the settings the index accepts describe the same surface.
func TestSharedEngineContractMatchesTheMCPCatalog(t *testing.T) {
	c := qt.New(t)
	frozen, err := parity.Load()
	c.Assert(err, qt.IsNil)
	var catalog []*mcp.Tool
	c.Assert(json.Unmarshal(hybridCatalog, &catalog), qt.IsNil)
	catalogNames := make([]string, 0, len(catalog))
	for _, tool := range catalog {
		catalogNames = append(catalogNames, tool.Name)
	}

	var engineTools []*mcp.Tool
	c.Assert(json.Unmarshal(engineCatalog, &engineTools), qt.IsNil)
	engineNames := make([]string, 0, len(engineTools))
	for _, tool := range engineTools {
		engineNames = append(engineNames, tool.Name)
	}

	var overrides []*mcp.Tool
	c.Assert(json.Unmarshal(engineOverrides, &overrides), qt.IsNil)
	for _, tool := range overrides {
		c.Assert(catalogNames, qt.Contains, tool.Name)
	}

	var advertised, defaults, engine, goplsd []string
	for _, tool := range frozen.Tools {
		switch tool.Catalog {
		case "default":
			defaults = append(defaults, tool.Name)
			advertised = append(advertised, tool.Name)
		case "optional":
			advertised = append(advertised, tool.Name)
		case "engine":
			engine = append(engine, tool.Name)
		case "goplsd":
			goplsd = append(goplsd, tool.Name)
		case "denied", "control":
		default:
			c.Fatalf("%s has catalog %q", tool.Name, tool.Catalog)
		}
	}
	c.Assert(slices.Sorted(slices.Values(advertised)), qt.DeepEquals, slices.Sorted(slices.Values(catalogNames)))
	c.Assert(slices.Sorted(slices.Values(engine)), qt.DeepEquals, slices.Sorted(slices.Values(engineNames)))
	c.Assert(slices.Sorted(slices.Values(defaults)), qt.DeepEquals, slices.Sorted(slices.Values(defaultHybridNativeTools)))
	c.Assert(slices.Sorted(slices.Values(goplsd)), qt.DeepEquals,
		slices.Sorted(slices.Values([]string{indexDefinition, indexReferences, indexBatch, hybridDefinition, hybridReferences})))

	values := map[string]json.RawMessage{
		"directoryFilters":        json.RawMessage(`["-vendor"]`),
		"fileWatcher":             json.RawMessage(`"off"`),
		"verboseWorkDoneProgress": json.RawMessage(`true`),
		"diagnosticsDelay":        json.RawMessage(`"1s"`),
	}
	for _, setting := range frozen.Settings {
		value, ok := values[setting.Setting]
		if !ok {
			value = json.RawMessage(`true`)
		}
		err := validateIndexSettings(map[string]json.RawMessage{setting.Setting: value})
		c.Assert(err == nil, qt.Equals, setting.Index, qt.Commentf("%s: %v", setting.Setting, err))
	}
}

// The native harness has a location for every code action kind and fix
// that it must exercise, and nothing else.
func TestSharedEngineBaselineHarnessCoversTheContract(t *testing.T) {
	c := qt.New(t)
	frozen, err := parity.Load()
	c.Assert(err, qt.IsNil)
	var kinds []string
	for _, action := range frozen.CodeActions {
		if action.Status != parity.Excluded {
			kinds = append(kinds, action.Kind)
		}
	}
	c.Assert(slices.Sorted(maps.Keys(baselineCodeActions)), qt.DeepEquals, slices.Sorted(slices.Values(kinds)))
	var fixes []string
	for _, fix := range frozen.Fixes {
		fixes = append(fixes, fix.Fix)
	}
	c.Assert(slices.Sorted(maps.Keys(baselineFixes)), qt.DeepEquals, slices.Sorted(slices.Values(fixes)))
	for name, where := range baselineCodeActions {
		c.Assert(where.rng(t), qt.IsNotNil, qt.Commentf("%s", name))
	}
	for name, fix := range baselineFixes {
		c.Assert(fix.at.rng(t), qt.IsNotNil, qt.Commentf("%s", name))
	}
	c.Assert(baselineHarnessCases(frozen, false), qt.Not(qt.HasLen), 0)
	c.Assert(baselineHarnessCases(frozen, true), qt.Contains, "mcp/go_call_hierarchy")
	c.Assert(baselineHarnessCases(frozen, true), qt.Contains, "mcp/go_symbol_source")
}
