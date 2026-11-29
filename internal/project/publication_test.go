package project

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
)

func TestRegistryReportsPublicationDespiteDurabilityFailure(t *testing.T) {
	t.Parallel()
	for _, remove := range []bool{false, true} {
		t.Run(fmt.Sprintf("remove=%t", remove), func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			r, _ := registryFixture(t)
			original, err := r.Add(t.Context(), Config{Root: t.TempDir()})
			c.Assert(err, qt.IsNil)
			failure := errors.New("injected directory sync failure")
			r.sync = func(*os.Root) error { return failure }
			var changed Project
			if remove {
				changed, err = r.Remove(t.Context(), original.ID, original.Revision)
			} else {
				original.Name = "committed update"
				changed, err = r.Update(t.Context(), original.ID, original.Revision, original.Config)
			}
			var committed *CommittedError
			c.Assert(err, qt.ErrorAs, &committed)
			c.Assert(err, qt.ErrorIs, failure)
			c.Assert(failureCode(t, err), qt.Equals, contract.CodeBackendFailure)
			c.Assert(changed.ID, qt.Equals, original.ID)
			current, err := r.Get(t.Context(), original.ID)
			if remove {
				c.Assert(failureCode(t, err), qt.Equals, contract.CodeUnknownContext)
			} else {
				c.Assert(err, qt.IsNil)
				c.Assert(current.Revision, qt.Equals, original.Revision+1)
				c.Assert(current.Name, qt.Equals, "committed update")
			}
		})
	}
}

func TestRegistryReplacementFailureKeepsPreviousState(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	r, directory := registryFixture(t)
	p, err := r.Add(t.Context(), Config{Root: t.TempDir()})
	c.Assert(err, qt.IsNil)
	before := readFile(t, filepath.Join(directory, "registry.json"))
	failure := errors.New("injected replacement failure")
	r.replace = func(*os.Root, string) error { return failure }
	p.Name = "must not be published"
	_, err = r.Update(t.Context(), p.ID, p.Revision, p.Config)
	c.Assert(err, qt.ErrorIs, failure)
	var committed *CommittedError
	c.Assert(err, qt.Not(qt.ErrorAs), &committed)
	c.Assert(readFile(t, filepath.Join(directory, "registry.json")), qt.DeepEquals, before)
}

func TestRegistryRejectsConfigurationThatExceedsLimitAfterDefaults(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	r, _ := registryFixture(t)
	config := Config{Root: t.TempDir(), Profiles: map[string]Profile{"default": {Settings: map[string]json.RawMessage{"fixture": json.RawMessage(`""`)}}}}
	base, err := json.Marshal(config)
	c.Assert(err, qt.IsNil)
	config.Profiles["default"].Settings["fixture"] = json.RawMessage(`"` + strings.Repeat("x", registryLimit/2-len(base)) + `"`)
	input, err := json.Marshal(config)
	c.Assert(err, qt.IsNil)
	c.Assert(input, qt.HasLen, registryLimit/2)
	_, err = r.Add(t.Context(), config)
	c.Assert(failureCode(t, err), qt.Equals, contract.CodeInvalidConfiguration)
	projects, err := r.List(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(projects, qt.HasLen, 0)
	_, err = r.Add(t.Context(), Config{Root: config.Root})
	c.Assert(err, qt.IsNil)
}

func TestRegistryByteLimitIncludesFinalNewline(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	r, directory := registryFixture(t)
	state := diskState{Version: SchemaVersion}
	for index := range 3 {
		config, err := Validate(Config{Root: filepath.Join(t.TempDir(), fmt.Sprint(index)), Profiles: map[string]Profile{"default": {Settings: map[string]json.RawMessage{"fixture": json.RawMessage(`"` + strings.Repeat("x", 1<<20) + `"`)}}}})
		c.Assert(err, qt.IsNil)
		state.Projects = append(state.Projects, diskProject{Config: config, ID: fmt.Sprintf("p-%d", index), ResolvedRoot: config.Root, Revision: 1})
	}
	data, err := json.MarshalIndent(state, "", "  ")
	c.Assert(err, qt.IsNil)
	padding := registryLimit - 1 - len(data)
	state.Projects[2].Profiles["default"].Settings["fixture"] = json.RawMessage(`"` + strings.Repeat("x", (1<<20)+padding) + `"`)
	root, err := os.OpenRoot(directory)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(root.Close(), qt.IsNil) })
	published, err := r.writeState(root, state)
	c.Assert(err, qt.IsNil)
	c.Assert(published, qt.IsTrue)
	before := readFile(t, filepath.Join(directory, "registry.json"))
	c.Assert(before, qt.HasLen, registryLimit)
	loaded, err := r.List(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(loaded, qt.HasLen, 3)
	state.Projects[2].Profiles["default"].Settings["fixture"] = json.RawMessage(`"` + strings.Repeat("x", (1<<20)+padding+1) + `"`)
	published, err = r.writeState(root, state)
	c.Assert(failureCode(t, err), qt.Equals, contract.CodeResourceExhausted)
	c.Assert(published, qt.IsFalse)
	c.Assert(readFile(t, filepath.Join(directory, "registry.json")), qt.DeepEquals, before)
}
