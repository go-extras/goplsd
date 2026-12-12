package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/watch"
)

func TestIndexedMCPStoreRestoresOnlyMatchingDependencyAndProfile(t *testing.T) {
	runIndexedMCPStoreRestores(t, editorFixtureSetup{})
}

// The persisted index store is compatible with engine sessions: restarts
// restore only matching artifacts, and the engine oracle agrees with them.
func TestEngineIndexedMCPStoreRestoresOnlyMatchingDependencyAndProfile(t *testing.T) {
	runIndexedMCPStoreRestores(t, editorFixtureSetup{embedded: true, sharing: true})
}

func runIndexedMCPStoreRestores(t *testing.T, backend editorFixtureSetup) {
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()
	dirs := newEditorFixtureDirs(t)
	store := artifactStoreDir(t)
	const first, second = "first", "second"
	const base, tagged = "standard.go", "extra.go"
	profileProbe := differentialProbe{name: "profile-specific declaration", file: "fixture.go", anchor: "Selected()", identifier: "Selected"}
	dependencyProbe := differentialProbe{name: "replacement declaration", file: "fixture.go", anchor: "replacement.Lookup()", identifier: "Lookup"}

	for i, step := range []struct {
		name, dependency, declaration                     string
		restored, rewriteModule, previousEngine, rollback bool
	}{
		{name: "fill", dependency: first, declaration: base, rewriteModule: true},
		{name: "restore", dependency: first, declaration: base, restored: true},
		{name: "different broker build", dependency: first, declaration: base, previousEngine: true},
		{name: "return to original build", dependency: first, declaration: base, restored: true, rollback: true},
		{name: "change local replacement", dependency: second, declaration: base, rewriteModule: true},
		{name: "change build tags", dependency: second, declaration: tagged},
	} {
		if !backend.embedded && (step.previousEngine || step.rollback) {
			continue
		}
		if !t.Run(step.name, func(t *testing.T) {
			c := qt.New(t)
			write := func(name, contents string) {
				t.Helper()
				path := filepath.Join(dirs.root, filepath.FromSlash(name))
				c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
				// #nosec G703 -- The path is a fixture inside this test's temporary root.
				c.Assert(os.WriteFile(path, []byte(contents), 0o600), qt.IsNil)
			}
			persister, closeStore := openTestPersister(t, ctx, store)
			f := newEditorFixtureWith(t, ctx, differentialLimits(), editorFixtureSetup{
				profiles: differentialProfiles, persister: persister, dirs: dirs, restart: i != 0,
				embedded: backend.embedded, sharing: backend.sharing, previousEngine: step.previousEngine,
			})
			defer func() {
				f.close(t)
				c.Check(closeStore(), qt.IsNil)
			}()
			if i == 0 {
				for _, name := range []string{"api.go", "external.go"} {
					c.Assert(os.Remove(filepath.Join(f.root, name)), qt.IsNil)
				}
				for _, replacement := range []string{first, second} {
					write(replacement+"/go.mod", "module example.test/replacement\n\ngo 1.26.11\n")
				}
				write(first+"/lookup.go", "package replacement\n\nfunc Lookup() int { return 1 }\n")
				write(second+"/lookup.go", "package replacement\n\ntype Result int\n\nfunc Lookup() Result { return 2 }\n")
				write("fixture.go", "package fixture\n\nimport \"example.test/replacement\"\n\nfunc Use() int { return Selected() + int(replacement.Lookup()) }\n")
				write(base, "//go:build !extra\n\npackage fixture\n\nfunc Selected() int { return 1 }\n")
				write(tagged, "//go:build extra\n\npackage fixture\n\nfunc Selected() int { return 2 }\n")
			}
			if step.rewriteModule {
				write("go.mod", "module example.test/lookup\n\ngo 1.26.11\n\nrequire example.test/replacement v1.0.0\nreplace example.test/replacement => ./"+step.dependency+"\n")
			}
			if step.declaration == tagged {
				registrations, err := f.s.registry.List(ctx)
				c.Assert(err, qt.IsNil)
				c.Assert(registrations, qt.HasLen, 1)
				reg := registrations[0]
				cfg := reg.Config
				profile := cfg.Profiles["default"]
				profile.Tags = []string{"extra"}
				cfg.Profiles["default"] = profile
				updated := f.s.Control(ctx, Request{Version: ProtocolVersion, Operation: "project.update", ID: reg.ID, Revision: reg.Revision, Config: &cfg})
				c.Assert(updated.Error, qt.IsNil)
			}

			client, closeClient := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: f.root, Indexed: true})
			defer closeClient()
			oracle, closeOracle := openDifferentialProfileOracle(t, ctx, f, f.root, "", []string{"fixture.go"})
			defer closeOracle()
			for _, check := range []struct {
				probe differentialProbe
				file  string
			}{{profileProbe, step.declaration}, {dependencyProbe, step.dependency + "/lookup.go"}} {
				args := indexedProbeArguments(t, f.root, check.probe)
				definition := callIndexedTool(t, ctx, client, indexDefinition, args).Locations
				c.Assert(definition, qt.HasLen, 1)
				expected, err := project.CanonicalPath(filepath.Join(f.root, filepath.FromSlash(check.file)))
				c.Assert(err, qt.IsNil)
				c.Assert(definition[0].URI, qt.Equals, watch.PathURI(expected))
				c.Assert(definition, qt.DeepEquals, nativeProbeLocations(t, ctx, oracle, f.root, check.probe, false))
			}
			args := indexedProbeArguments(t, f.root, profileProbe)
			references := callIndexedTool(t, ctx, client, indexReferences, args).Locations
			nativeReferences := nativeProbeLocations(t, ctx, oracle, f.root, profileProbe, true)
			sortIndexLocations(references)
			sortIndexLocations(nativeReferences)
			c.Assert(references, qt.HasLen, 2)
			c.Assert(references, qt.DeepEquals, nativeReferences)

			status := f.s.index.status()
			c.Assert(status.StoreErrors, qt.Equals, 0)
			if step.restored {
				c.Assert(status.TypeChecks, qt.Equals, 0, qt.Commentf("%+v", status))
				c.Assert(status.StoreHits > 0, qt.IsTrue, qt.Commentf("%+v", status))
			} else {
				c.Assert(status.TypeChecks > 0, qt.IsTrue, qt.Commentf("%+v", status))
			}
		}) {
			return
		}
	}
}
