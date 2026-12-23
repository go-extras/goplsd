// Package parity holds the frozen compatibility contract that a shared
// semantic engine must meet before it replaces the native gopls backend
// (issue #341).
//
// The contract lists every MCP tool, LSP method, executeCommand command,
// apply_fix fix, code action kind, code lens, inlay hint and gopls setting of
// the qualified backend. Each entry names its current owner, whether the
// shared engine provides it, and the tests that pin its behavior. Tests in
// this package and in the packages that implement each surface fail when the
// code or the qualified backend no longer matches the contract.
package parity

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
)

//go:embed contract.json baseline
var files embed.FS

// Status says whether the shared engine provides an entry.
type Status string

const (
	// Missing entries are served only by the native backend.
	Missing Status = "missing"
	// Partial entries have a shared implementation for a documented subset;
	// the rest is native or refused.
	Partial Status = "partial"
	// Shared entries run without native semantic delegation.
	Shared Status = "shared"
	// Excluded entries are refused or made unusable by goplsd policy. The
	// contract does not ask the shared engine to provide them.
	Excluded Status = "excluded"
)

// Owners of the current implementation.
const (
	OwnerNative = "native-gopls"
	OwnerIndex  = "goplsd-index"
	OwnerHybrid = "goplsd-hybrid"
	OwnerGoplsd = "goplsd"
	// OwnerEngine is the gopls core embedded in goplsd (serve --engine).
	// Hybrid and native backends stay the default until it qualifies.
	OwnerEngine = "goplsd-engine"
)

// Requirement is the part of an entry that every surface records.
type Requirement struct {
	// Owner is the implementation that serves the entry: for a shared
	// entry, the one that serves it without native delegation, which for
	// goplsd-engine means when serve --engine selects the engine.
	Owner  string `json:"owner,omitempty"`
	Status Status `json:"status,omitempty"`
	// Inputs, Outputs, Scope, Profiles, Configuration and Errors describe
	// the behavior that a replacement must preserve.
	Inputs        string `json:"inputs,omitempty"`
	Outputs       string `json:"outputs,omitempty"`
	Scope         string `json:"scope,omitempty"`
	Profiles      string `json:"profiles,omitempty"`
	Configuration string `json:"configuration,omitempty"`
	Errors        string `json:"errors,omitempty"`
	// Conformance names the tests that pin the behavior, as Go test names
	// with optional subtest paths.
	Conformance []string `json:"conformance,omitempty"`
	// Gap says what the shared engine still lacks. It is required for
	// missing and partial entries and forbidden otherwise.
	Gap string `json:"gap,omitempty"`
	// Reason says why an excluded entry is not required. It is required
	// for excluded entries and forbidden otherwise.
	Reason string `json:"reason,omitempty"`
}

// Tool is an MCP tool offered by goplsd or by the native backend.
type Tool struct {
	Name string `json:"name"`
	// Catalog is "default" or "optional" for native tools that Hybrid
	// advertises by default or after an mcpTools opt-in, "denied" for
	// native tools that the effect policy refuses, and "goplsd" for tools
	// that goplsd itself defines. "engine" marks a default tool of the
	// embedded core that the baseline backend does not have. "control" marks a broker control
	// operation that uses semantic analysis.
	Catalog string `json:"catalog"`
	// Effect is the editguard classification of a native tool.
	Effect string `json:"effect,omitempty"`
	Requirement
}

// Method is an LSP method that an editor session exchanges.
type Method struct {
	Method string `json:"method"`
	// Capability is the server capability that advertises the method, or
	// "lifecycle" for methods that every session uses.
	Capability string `json:"capability"`
	// Direction is "client" for messages the editor sends and "server" for
	// messages the backend sends.
	Direction string `json:"direction"`
	Requirement
}

// Command is a workspace/executeCommand command that the baseline
// advertises.
type Command struct {
	Command  string `json:"command"`
	Admitted bool   `json:"admitted"`
	Requirement
}

// Fix is a gopls.apply_fix fix name that the baseline dispatches.
type Fix struct {
	Fix      string `json:"fix"`
	Admitted bool   `json:"admitted"`
	Requirement
}

// CodeAction is a code action kind that the baseline produces.
type CodeAction struct {
	Kind string `json:"kind"`
	// Produces is "edit" for actions that carry their edit, or the command
	// that the action runs.
	Produces string `json:"produces"`
	Requirement
}

// Lens is a code lens and the command it runs.
type Lens struct {
	Lens    string `json:"lens"`
	Command string `json:"command"`
	Requirement
}

// Hint is an inlay hint kind.
type Hint struct {
	Hint string `json:"hint"`
	Requirement
}

// Setting is a gopls setting, or a goplsd-only profile setting.
type Setting struct {
	Setting string `json:"setting"`
	// Source is "gopls" for options listed by the baseline's api-json and
	// "goplsd" for settings that goplsd consumes itself.
	Source string `json:"source"`
	// Handling says how goplsd treats the value today: "managed" values are
	// set or constrained by goplsd, "profile" values come from the
	// registered profile, and "passthrough" values are forwarded unchanged.
	Handling string `json:"handling"`
	// Index is true if the saved-file index accepts a profile with the
	// setting.
	Index bool `json:"index"`
	Requirement
}

// Analysis records the analyzer baseline for diagnostics.
type Analysis struct {
	// Analyzers and DefaultEnabled count the baseline's analyzers and
	// those enabled without configuration.
	Analyzers      int `json:"analyzers"`
	DefaultEnabled int `json:"defaultEnabled"`
	Requirement
}

// Baseline identifies the qualified backend whose behavior is frozen.
type Baseline struct {
	Backend          string `json:"backend"`
	Variant          string `json:"variant"`
	SourceRevision   string `json:"sourceRevision"`
	ModuleSum        string `json:"moduleSum"`
	PatchSHA256      string `json:"patchSHA256"`
	MCPProtocol      string `json:"mcpProtocol"`
	MCPServerVersion string `json:"mcpServerVersion"`
	// LSPInitialize, API and Methods name the captured fixtures in this
	// package: the initialize exchange, the reduced api-json output and the
	// protocol method inventory derived from the pinned source.
	LSPInitialize string `json:"lspInitialize"`
	API           string `json:"api"`
	Methods       string `json:"methods"`
}

// Contract is the complete frozen contract.
type Contract struct {
	Issue       int                    `json:"issue"`
	Baseline    Baseline               `json:"baseline"`
	Defaults    map[string]Requirement `json:"defaults"`
	Tools       []Tool                 `json:"tools"`
	Methods     []Method               `json:"methods"`
	Commands    []Command              `json:"commands"`
	Fixes       []Fix                  `json:"fixes"`
	CodeActions []CodeAction           `json:"codeActions"`
	Lenses      []Lens                 `json:"lenses"`
	Hints       []Hint                 `json:"hints"`
	Settings    []Setting              `json:"settings"`
	Analysis    Analysis               `json:"analysis"`
}

// Sections lists the keys of Contract.Defaults, one per entry kind.
var Sections = []string{"tools", "methods", "commands", "fixes", "codeActions", "lenses", "hints", "settings", "analysis"}

// Load decodes the embedded contract, applies the per-section defaults to
// each entry and validates the result.
func Load() (*Contract, error) {
	data, err := files.ReadFile("contract.json")
	if err != nil {
		return nil, err
	}
	return Decode(data)
}

// Decode is Load for a contract supplied by the caller.
func Decode(data []byte) (*Contract, error) {
	var c Contract
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("decode the parity contract: %w", err)
	}
	for _, section := range Sections {
		if _, ok := c.Defaults[section]; !ok {
			return nil, fmt.Errorf("parity contract has no defaults for %s", section)
		}
	}
	for key := range c.Defaults {
		if !slices.Contains(Sections, key) {
			return nil, fmt.Errorf("parity contract has defaults for unknown section %q", key)
		}
	}
	c.each(func(section, _ string, r *Requirement) { r.inherit(c.Defaults[section]) })
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// Fixture reads a captured baseline file named by Baseline.
func Fixture(name string) ([]byte, error) {
	return fs.ReadFile(files, name)
}

func (r *Requirement) inherit(defaults Requirement) {
	for _, field := range []struct{ value, fallback *string }{
		{&r.Owner, &defaults.Owner}, {&r.Inputs, &defaults.Inputs}, {&r.Outputs, &defaults.Outputs},
		{&r.Scope, &defaults.Scope}, {&r.Profiles, &defaults.Profiles}, {&r.Configuration, &defaults.Configuration},
		{&r.Errors, &defaults.Errors},
	} {
		if *field.value == "" {
			*field.value = *field.fallback
		}
	}
	if r.Status == "" {
		r.Status = defaults.Status
	}
	if r.Gap == "" && (r.Status == Missing || r.Status == Partial) {
		r.Gap = defaults.Gap
	}
	if r.Reason == "" && r.Status == Excluded {
		r.Reason = defaults.Reason
	}
	if len(r.Conformance) == 0 {
		r.Conformance = slices.Clone(defaults.Conformance)
	}
}

// each visits every entry with its section and name.
func (c *Contract) each(visit func(section, name string, r *Requirement)) {
	for i := range c.Tools {
		visit("tools", c.Tools[i].Name, &c.Tools[i].Requirement)
	}
	for i := range c.Methods {
		visit("methods", c.Methods[i].Method, &c.Methods[i].Requirement)
	}
	for i := range c.Commands {
		visit("commands", c.Commands[i].Command, &c.Commands[i].Requirement)
	}
	for i := range c.Fixes {
		visit("fixes", c.Fixes[i].Fix, &c.Fixes[i].Requirement)
	}
	for i := range c.CodeActions {
		visit("codeActions", c.CodeActions[i].Kind, &c.CodeActions[i].Requirement)
	}
	for i := range c.Lenses {
		visit("lenses", c.Lenses[i].Lens, &c.Lenses[i].Requirement)
	}
	for i := range c.Hints {
		visit("hints", c.Hints[i].Hint, &c.Hints[i].Requirement)
	}
	for i := range c.Settings {
		visit("settings", c.Settings[i].Setting, &c.Settings[i].Requirement)
	}
	visit("analysis", "analyzers", &c.Analysis.Requirement)
}

// Each calls visit for every entry. The requirement is a copy.
func (c *Contract) Each(visit func(section, name string, r Requirement)) {
	c.each(func(section, name string, r *Requirement) { visit(section, name, *r) })
}

var conformanceName = regexp.MustCompile(`^Test[A-Za-z0-9_]+(/[^/\s]+)*$`)

func (c *Contract) validate() error {
	if c.Issue != 341 || c.Baseline.Backend == "" || c.Baseline.Variant == "" || c.Baseline.SourceRevision == "" ||
		c.Baseline.ModuleSum == "" || c.Baseline.PatchSHA256 == "" || c.Baseline.MCPProtocol == "" || c.Baseline.MCPServerVersion == "" {
		return errors.New("parity contract has an incomplete baseline")
	}
	for _, name := range []string{c.Baseline.LSPInitialize, c.Baseline.API, c.Baseline.Methods} {
		if _, err := Fixture(name); err != nil {
			return fmt.Errorf("parity contract baseline fixture %q: %w", name, err)
		}
	}
	var errs []error
	seen := make(map[string]bool)
	c.each(func(section, name string, r *Requirement) {
		key := section + "/" + name
		fail := func(format string, args ...any) {
			errs = append(errs, fmt.Errorf("%s: "+format, append([]any{key}, args...)...))
		}
		if name == "" {
			fail("empty name")
		}
		if seen[key] {
			fail("duplicate entry")
		}
		seen[key] = true
		if !slices.Contains([]string{OwnerNative, OwnerIndex, OwnerHybrid, OwnerGoplsd, OwnerEngine}, r.Owner) {
			fail("unknown owner %q", r.Owner)
		}
		switch r.Status {
		case Missing, Partial, Shared, Excluded:
		default:
			fail("unknown status %q", r.Status)
		}
		if (r.Gap != "") != (r.Status == Missing || r.Status == Partial) {
			fail("status %s with gap %q: only missing and partial entries record a gap", r.Status, r.Gap)
		}
		if (r.Reason != "") != (r.Status == Excluded) {
			fail("status %s with reason %q: only excluded entries record a reason", r.Status, r.Reason)
		}
		if r.Status == Shared && r.Owner == OwnerNative {
			fail("a shared entry cannot be owned by the native backend")
		}
		for field, value := range map[string]string{"inputs": r.Inputs, "outputs": r.Outputs, "scope": r.Scope,
			"profiles": r.Profiles, "configuration": r.Configuration, "errors": r.Errors} {
			if value == "" {
				fail("missing %s", field)
			}
		}
		if len(r.Conformance) == 0 {
			fail("no conformance case")
		}
		for _, test := range r.Conformance {
			if !conformanceName.MatchString(test) {
				fail("malformed conformance case %q", test)
			}
		}
	})
	return errors.Join(errs...)
}
