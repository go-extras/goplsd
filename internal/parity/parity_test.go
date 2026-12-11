package parity

import (
	"encoding/json"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/editguard"
)

func load(t *testing.T) *Contract {
	t.Helper()
	contract, err := Load()
	qt.New(t).Assert(err, qt.IsNil)
	return contract
}

func fixture(t *testing.T, name string, value any) {
	t.Helper()
	c := qt.New(t)
	data, err := Fixture(name)
	c.Assert(err, qt.IsNil)
	c.Assert(json.Unmarshal(data, value), qt.IsNil)
}

type initializeFixture struct {
	ClientCapabilities    map[string]any `json:"clientCapabilities"`
	InitializationOptions map[string]any `json:"initializationOptions"`
	InitializeResult      struct {
		Capabilities map[string]json.RawMessage `json:"capabilities"`
	} `json:"initializeResult"`
}

type apiFixture struct {
	Options   []struct{ Name string }  `json:"options"`
	Analyzers []struct{ Default bool } `json:"analyzers"`
	Lenses    []struct{ Lens string }  `json:"lenses"`
	Hints     []struct{ Name string }  `json:"hints"`
}

type methodsFixture struct {
	Implemented     []string `json:"implemented"`
	Unimplemented   []string `json:"unimplemented"`
	Protocol        []string `json:"protocol"`
	ServerInitiated []string `json:"serverInitiated"`
}

func TestContractMethodsMatchTheBaselineInventory(t *testing.T) {
	c := qt.New(t)
	contract := load(t)
	var methods methodsFixture
	fixture(t, contract.Baseline.Methods, &methods)
	var initialize initializeFixture
	fixture(t, contract.Baseline.LSPInitialize, &initialize)

	var client, server []string
	for _, method := range contract.Methods {
		switch method.Direction {
		case "client":
			client = append(client, method.Method)
		case "server":
			server = append(server, method.Method)
			c.Assert(method.Capability, qt.Equals, "server")
		default:
			c.Fatalf("%s has direction %q", method.Method, method.Direction)
		}
	}
	slices.Sort(client)
	slices.Sort(server)
	c.Assert(client, qt.DeepEquals, slices.Sorted(slices.Values(append(slices.Clone(methods.Implemented), methods.Protocol...))))
	c.Assert(server, qt.DeepEquals, slices.Sorted(slices.Values(methods.ServerInitiated)))
	for _, method := range methods.Unimplemented {
		c.Assert(client, qt.Not(qt.Contains), method, qt.Commentf("%s is unimplemented upstream", method))
	}

	// Every advertised capability is accounted for by a method, so a new
	// baseline capability fails here until the contract covers it.
	advertised := slices.Sorted(maps.Keys(initialize.InitializeResult.Capabilities))
	covered := make(map[string]bool)
	for _, method := range contract.Methods {
		covered[method.Capability] = true
		switch method.Capability {
		case "lifecycle", "unadvertised", "server":
		default:
			c.Assert(advertised, qt.Contains, method.Capability, qt.Commentf("%s", method.Method))
		}
	}
	for _, capability := range advertised {
		c.Assert(covered[capability], qt.IsTrue, qt.Commentf("capability %s", capability))
	}
}

func TestContractCommandsCodeActionsLensesAndHintsMatchTheBaseline(t *testing.T) {
	c := qt.New(t)
	contract := load(t)
	var initialize initializeFixture
	fixture(t, contract.Baseline.LSPInitialize, &initialize)
	var execute struct{ Commands []string }
	c.Assert(json.Unmarshal(initialize.InitializeResult.Capabilities["executeCommandProvider"], &execute), qt.IsNil)
	var codeActions struct{ CodeActionKinds []string }
	c.Assert(json.Unmarshal(initialize.InitializeResult.Capabilities["codeActionProvider"], &codeActions), qt.IsNil)
	var api apiFixture
	fixture(t, contract.Baseline.API, &api)

	commands := make(map[string]Command)
	for _, command := range contract.Commands {
		commands[command.Command] = command
		c.Assert(command.Admitted, qt.Equals, command.Status != Excluded, qt.Commentf("%s", command.Command))
	}
	c.Assert(slices.Sorted(maps.Keys(commands)), qt.DeepEquals, slices.Sorted(slices.Values(execute.Commands)))

	var kinds []string
	for _, action := range contract.CodeActions {
		kinds = append(kinds, action.Kind)
		if action.Produces != "edit" {
			command, ok := commands[action.Produces]
			c.Assert(ok, qt.IsTrue, qt.Commentf("%s produces unknown command %s", action.Kind, action.Produces))
			c.Assert(action.Status == Excluded, qt.Equals, !command.Admitted, qt.Commentf("%s", action.Kind))
		}
	}
	for _, kind := range codeActions.CodeActionKinds {
		c.Assert(kinds, qt.Contains, kind, qt.Commentf("advertised code action kind"))
	}

	for _, fix := range contract.Fixes {
		c.Assert(fix.Admitted, qt.IsTrue)
	}
	c.Assert(commands["gopls.apply_fix"].Admitted, qt.IsTrue)

	var lenses []string
	for _, lens := range contract.Lenses {
		lenses = append(lenses, lens.Lens)
		command, ok := commands[lens.Command]
		c.Assert(ok, qt.IsTrue, qt.Commentf("lens %s runs unknown command %s", lens.Lens, lens.Command))
		// A lens is excluded only because its command is refused.
		c.Assert(lens.Status == Excluded, qt.Equals, !command.Admitted)
	}
	var baselineLenses []string
	for _, lens := range api.Lenses {
		baselineLenses = append(baselineLenses, lens.Lens)
	}
	c.Assert(lenses, qt.DeepEquals, baselineLenses)

	var hints, baselineHints []string
	for _, hint := range contract.Hints {
		hints = append(hints, hint.Hint)
	}
	for _, hint := range api.Hints {
		baselineHints = append(baselineHints, hint.Name)
	}
	c.Assert(hints, qt.DeepEquals, baselineHints)
	// The baseline client enables every hint so the harness can observe them.
	enabled, ok := initialize.InitializationOptions["hints"].(map[string]any)
	c.Assert(ok, qt.IsTrue)
	c.Assert(slices.Sorted(maps.Keys(enabled)), qt.DeepEquals, slices.Sorted(slices.Values(baselineHints)))
}

func TestContractSettingsAndAnalyzersMatchTheBaseline(t *testing.T) {
	c := qt.New(t)
	contract := load(t)
	var api apiFixture
	fixture(t, contract.Baseline.API, &api)
	var gopls []string
	for _, setting := range contract.Settings {
		switch setting.Source {
		case "gopls":
			gopls = append(gopls, setting.Setting)
		case "gopls-internal", "goplsd":
		default:
			c.Fatalf("%s has source %q", setting.Setting, setting.Source)
		}
		c.Assert([]string{"managed", "profile", "passthrough"}, qt.Contains, setting.Handling, qt.Commentf("%s", setting.Setting))
	}
	var options []string
	for _, option := range api.Options {
		options = append(options, option.Name)
	}
	c.Assert(gopls, qt.DeepEquals, options)

	enabled := 0
	for _, analyzer := range api.Analyzers {
		if analyzer.Default {
			enabled++
		}
	}
	c.Assert(contract.Analysis.Analyzers, qt.Equals, len(api.Analyzers))
	c.Assert(contract.Analysis.DefaultEnabled, qt.Equals, enabled)
}

// The baseline is the backend that build-backend.py builds and the release
// fixture qualifies, and the effect audit names the same release.
func TestContractBaselineIsTheQualifiedBackend(t *testing.T) {
	c := qt.New(t)
	contract := load(t)
	root := repositoryRoot(t)
	script, err := os.ReadFile(filepath.Join(root, "scripts", "build-backend.py")) // #nosec G304 -- a fixed file of this module.
	c.Assert(err, qt.IsNil)
	constant := func(name string) string {
		match := regexp.MustCompile(`(?m)^` + name + ` = "([^"]+)"$`).FindSubmatch(script)
		c.Assert(match, qt.HasLen, 2, qt.Commentf("%s in build-backend.py", name))
		return string(match[1])
	}
	base := contract.Baseline
	c.Assert(base.Backend, qt.Equals, "gopls/"+constant("VERSION"))
	c.Assert(base.Variant, qt.Equals, constant("VARIANT"))
	c.Assert(base.SourceRevision, qt.Equals, constant("REVISION"))
	c.Assert(base.ModuleSum, qt.Equals, constant("MODULE_SUM"))
	c.Assert(base.PatchSHA256, qt.Equals, constant("PATCH_SUM"))
	c.Assert(editguard.AuditedBackend, qt.Equals, base.Backend)

	var release struct {
		Release struct {
			Version, ModuleSum, SourceRevision, MCPProtocolVersion, MCPServerVersion string
		}
	}
	data, err := os.ReadFile(filepath.Join(root, "internal", "backend", "testdata", "releases", constant("VERSION")+".json")) // #nosec G304 -- the release fixture of this module.
	c.Assert(err, qt.IsNil)
	c.Assert(json.Unmarshal(data, &release), qt.IsNil)
	c.Assert(release.Release.ModuleSum, qt.Equals, base.ModuleSum)
	c.Assert(release.Release.SourceRevision, qt.Equals, base.SourceRevision)
	c.Assert(release.Release.MCPProtocolVersion, qt.Equals, base.MCPProtocol)
	c.Assert(release.Release.MCPServerVersion, qt.Equals, base.MCPServerVersion)

	audit := editguard.NativeAudit()
	var native []string
	for _, tool := range contract.Tools {
		if tool.Catalog == "goplsd" || tool.Catalog == "control" {
			continue
		}
		native = append(native, tool.Name)
		c.Assert(string(audit[tool.Name]), qt.Equals, tool.Effect, qt.Commentf("%s", tool.Name))
		c.Assert(tool.Status == Excluded, qt.Equals, audit[tool.Name] == editguard.DeniedSubprocess)
	}
	c.Assert(slices.Sorted(slices.Values(native)), qt.DeepEquals, slices.Sorted(maps.Keys(audit)))
}

// Each conformance case names a test function that exists in the module.
// Subtest paths are checked by the packages that own those tests.
func TestContractConformanceCasesExist(t *testing.T) {
	c := qt.New(t)
	contract := load(t)
	root := repositoryRoot(t)
	declared := make(map[string]bool)
	function := regexp.MustCompile(`(?m)^func (Test[A-Za-z0-9_]+)\(t \*testing\.T\)`)
	module, err := os.OpenRoot(root)
	c.Assert(err, qt.IsNil)
	defer func() { c.Check(module.Close(), qt.IsNil) }()
	files := module.FS()
	c.Assert(fs.WalkDir(files, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && (entry.Name() == ".git" || entry.Name() == ".tools" || entry.Name() == "testdata") {
			return fs.SkipDir
		}
		if entry.IsDir() || !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		data, err := fs.ReadFile(files, path)
		if err != nil {
			return err
		}
		for _, match := range function.FindAllSubmatch(data, -1) {
			declared[string(match[1])] = true
		}
		return nil
	}), qt.IsNil)
	contract.Each(func(section, name string, r Requirement) {
		for _, test := range r.Conformance {
			top, _, _ := strings.Cut(test, "/")
			c.Check(declared[top], qt.IsTrue, qt.Commentf("%s/%s names missing test %s", section, name, test))
		}
	})
}

func TestDecodeRejectsIncompleteEntries(t *testing.T) {
	data, err := files.ReadFile("contract.json")
	qt.New(t).Assert(err, qt.IsNil)
	tests := []struct {
		name   string
		change func(*editableContract)
		want   string
	}{{
		name:   "missing gap",
		change: func(c *editableContract) { delete(c.Defaults["tools"], "gap") },
		want:   "only missing and partial entries record a gap",
	}, {
		name:   "gap on a shared entry",
		change: func(c *editableContract) { c.tool("goplsd_index_batch")["gap"] = "x" },
		want:   "only missing and partial entries record a gap",
	}, {
		name:   "excluded entry without a reason",
		change: func(c *editableContract) { delete(c.tool("go_vulncheck"), "reason") },
		want:   "only excluded entries record a reason",
	}, {
		name:   "unknown owner",
		change: func(c *editableContract) { c.tool("go_search")["owner"] = "somebody" },
		want:   `unknown owner "somebody"`,
	}, {
		name:   "unknown status",
		change: func(c *editableContract) { c.tool("go_search")["status"] = "done" },
		want:   `unknown status "done"`,
	}, {
		name: "shared entry owned by native",
		change: func(c *editableContract) {
			c.tool("go_search")["status"] = "shared"
			delete(c.Defaults["tools"], "gap")
		},
		want: "cannot be owned by the native backend",
	}, {
		name:   "missing description",
		change: func(c *editableContract) { delete(c.Defaults["hints"], "errors") },
		want:   "missing errors",
	}, {
		name:   "no conformance case",
		change: func(c *editableContract) { delete(c.tool("go_search"), "conformance") },
		want:   "no conformance case",
	}, {
		name:   "malformed conformance case",
		change: func(c *editableContract) { c.tool("go_search")["conformance"] = []any{"go_search works"} },
		want:   "malformed conformance case",
	}, {
		name:   "duplicate entry",
		change: func(c *editableContract) { c.Tools = append(c.Tools, c.Tools[0]) },
		want:   "duplicate entry",
	}, {
		name:   "missing section defaults",
		change: func(c *editableContract) { delete(c.Defaults, "lenses") },
		want:   "no defaults for lenses",
	}, {
		name:   "unknown section defaults",
		change: func(c *editableContract) { c.Defaults["extras"] = map[string]any{} },
		want:   `unknown section "extras"`,
	}, {
		name:   "missing baseline fixture",
		change: func(c *editableContract) { c.Baseline["methods"] = "baseline/none.json" },
		want:   "baseline fixture",
	}}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			var contract map[string]json.RawMessage
			c.Assert(json.Unmarshal(data, &contract), qt.IsNil)
			editable := &editableContract{t: t}
			c.Assert(json.Unmarshal(contract["defaults"], &editable.Defaults), qt.IsNil)
			c.Assert(json.Unmarshal(contract["tools"], &editable.Tools), qt.IsNil)
			c.Assert(json.Unmarshal(contract["baseline"], &editable.Baseline), qt.IsNil)
			test.change(editable)
			for key, value := range map[string]any{"defaults": editable.Defaults, "tools": editable.Tools, "baseline": editable.Baseline} {
				contract[key], err = json.Marshal(value)
				c.Assert(err, qt.IsNil)
			}
			changed, err := json.Marshal(contract)
			c.Assert(err, qt.IsNil)
			_, err = Decode(changed)
			c.Assert(err, qt.ErrorMatches, `(?s).*(`+test.want+`).*`)
		})
	}
}

// editableContract holds the parts of the contract that the rejection cases
// change.
type editableContract struct {
	t        *testing.T
	Defaults map[string]map[string]any
	Tools    []map[string]any
	Baseline map[string]any
}

func (c *editableContract) tool(name string) map[string]any {
	for _, tool := range c.Tools {
		if tool["name"] == name {
			return tool
		}
	}
	c.t.Fatalf("no tool %s", name)
	return nil
}

func repositoryRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	qt.New(t).Assert(err, qt.IsNil)
	_, err = os.Stat(filepath.Join(root, "go.mod"))
	qt.New(t).Assert(err, qt.IsNil)
	return root
}
