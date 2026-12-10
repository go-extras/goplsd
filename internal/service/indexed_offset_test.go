package service

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/watch"
)

// An indexed lookup takes the saved file's byte offset like the native route
// does. A byte inside a UTF-8 code point, or past the end of the file, is an
// invalid position; it must not select the identifier around it.
func TestIndexedMCPRejectsOffsetsOutsideCodePoints(t *testing.T) {
	c := qt.New(t)
	ctx, stop := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(stop)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	const source = "package fixture\n\nfunc passé() {}\nfunc 𝔸() {}\nfunc Use() { passé(); 𝔸() }\n"
	name := filepath.Join(root, "fixture.go")
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.test/offsets\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(name, []byte(source), 0o600), qt.IsNil)
	s, factory, runtimeDir := serveIndexedFixture(t, ctx)
	registration := s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{
		Root: root, Profiles: map[string]project.Profile{"default": {GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off"}},
	}})
	c.Assert(registration.Error, qt.IsNil)
	uri := watch.PathURI(name)
	twoByte := strings.LastIndex(source, "é")
	fourByte := strings.LastIndex(source, "𝔸")
	arguments := func(offset int) map[string]any { return map[string]any{"uri": uri, "byteOffset": offset} }
	query := func(operation string, offset int) map[string]any {
		return map[string]any{"operation": operation, "uri": uri, "byteOffset": offset}
	}
	invalid := []struct {
		name   string
		offset int
	}{
		{"second byte of a 2-byte rune", twoByte + 1},
		{"second byte of a 4-byte rune", fourByte + 1},
		{"third byte of a 4-byte rune", fourByte + 2},
		{"fourth byte of a 4-byte rune", fourByte + 3},
		{"past the end of the file", len(source) + 1},
	}

	indexed, _ := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: root, Indexed: true})
	// Rune starts inside a non-ASCII identifier select it.
	for offset, line := range map[int]int{twoByte: 2, fourByte: 3} {
		definition := callIndexedTool(t, ctx, indexed, indexDefinition, arguments(offset))
		c.Assert(definition.Locations, qt.HasLen, 1)
		c.Assert(definition.Locations[0].Range.Start.Line, qt.Equals, line)
		c.Assert(callIndexedTool(t, ctx, indexed, indexReferences, arguments(offset)).Locations, qt.HasLen, 2)
	}
	// The end of the file is a valid position that names no identifier.
	for _, tool := range []string{indexDefinition, indexReferences} {
		result, err := indexed.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: arguments(len(source))})
		c.Assert(err, qt.IsNil)
		assertIndexedSnapshotFailure(t, result, contract.CodeIndexQuery)
	}
	_, version := callIndexedBatchVersion(t, ctx, indexed, "", query("definition", twoByte))
	c.Assert(version.Snapshot, qt.Not(qt.Equals), "")
	for _, test := range invalid {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			for _, tool := range []string{indexDefinition, indexReferences} {
				result, err := indexed.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: arguments(test.offset)})
				c.Assert(err, qt.IsNil)
				assertIndexedSnapshotFailure(t, result, contract.CodeInvalidConfiguration)
			}
			// A latest batch and a historical batch fail as a whole.
			queries := []map[string]any{query("definition", twoByte), query("references", test.offset)}
			result, err := indexed.CallTool(ctx, &mcp.CallToolParams{Name: indexBatch, Arguments: map[string]any{"queries": queries}})
			c.Assert(err, qt.IsNil)
			assertIndexedSnapshotFailure(t, result, contract.CodeInvalidConfiguration)
			expectIndexedSnapshotFailure(t, ctx, indexed, version.Snapshot, contract.CodeInvalidConfiguration, queries...)
		})
	}

	// The hybrid tools refuse the same positions before any native fallback.
	hybrid, _ := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: root, Hybrid: true})
	for _, test := range invalid {
		for _, tool := range []string{hybridDefinition, hybridReferences} {
			result, err := hybrid.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: arguments(test.offset)})
			c.Assert(err, qt.IsNil)
			assertIndexedSnapshotFailure(t, result, contract.CodeInvalidConfiguration)
		}
	}
	c.Assert(factory.opens.Load(), qt.Equals, int32(0))
	// The end of the file names no indexed identifier, but it is a valid
	// position, so the hybrid route tries its eligible native fallback.
	result, err := hybrid.CallTool(ctx, &mcp.CallToolParams{Name: hybridDefinition, Arguments: arguments(len(source))})
	c.Assert(err, qt.IsNil)
	assertIndexedSnapshotFailure(t, result, contract.CodeBackendFailure)
	c.Assert(factory.opens.Load(), qt.Not(qt.Equals), int32(0))
}

// The position check applies the native rules to bytes that match the
// generation's inventory. A file outside that inventory, or one that changed
// since, cannot vouch for an offset.
func TestIndexedPositionReadsGenerationBytes(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root, err := project.CanonicalPath(t.TempDir())
	c.Assert(err, qt.IsNil)
	const source = "package fixture\r\n\r\nvar é = 1\r\n"
	name := filepath.Join(root, "fixture.go")
	c.Assert(os.WriteFile(name, []byte(source), 0o600), qt.IsNil)
	inputs := scannedInputs(t, root)
	check := func(session *indexedSession, inputs *lineDirectiveInputs, path string, offset int) contract.Code {
		t.Helper()
		err := session.validateSavedPosition(t.Context(), contract.Identity{}, inputs, path, offset, false)
		if err == nil {
			return ""
		}
		var failure *contract.Error
		c.Assert(err, qt.ErrorAs, &failure)
		return failure.Data().Code
	}
	session := &indexedSession{root: root, pool: &indexPool{maxBytes: 1 << 20}}
	accent := strings.Index(source, "é")
	for offset, code := range map[int]contract.Code{
		accent:                      "",
		len(source):                 "",
		accent + 1:                  contract.CodeInvalidConfiguration,
		strings.Index(source, "\n"): contract.CodeInvalidConfiguration,
		len(source) + 1:             contract.CodeInvalidConfiguration,
	} {
		c.Assert(check(session, inputs, name, offset), qt.Equals, code, qt.Commentf("offset %d", offset))
	}
	c.Assert(check(session, nil, name, accent), qt.Equals, contract.CodeBackendFailure)
	c.Assert(check(&indexedSession{root: root, pool: &indexPool{maxBytes: 4}}, inputs, name, accent), qt.Equals, contract.CodeResourceExhausted)
	unobserved := filepath.Join(root, "unobserved.go")
	c.Assert(os.WriteFile(unobserved, []byte(source), 0o600), qt.IsNil)
	c.Assert(check(session, inputs, unobserved, accent), qt.Equals, contract.CodePermissionDenied)
	// The edited file would accept the offset, but it is not the generation's.
	c.Assert(os.WriteFile(name, []byte("package fixture\n\nvar e = 1\n"), 0o600), qt.IsNil)
	c.Assert(check(session, inputs, name, accent+1), qt.Equals, contract.CodeNotReady)
	// A historical query cannot verify its snapshot against the edited or removed file.
	historical := func(name string) contract.Code {
		var failure *contract.Error
		c.Assert(session.validateSavedPosition(t.Context(), contract.Identity{}, inputs, name, accent, true), qt.ErrorAs, &failure)
		return failure.Data().Code
	}
	c.Assert(historical(name), qt.Equals, contract.CodeStaleGeneration)
	c.Assert(os.Remove(name), qt.IsNil)
	c.Assert(historical(name), qt.Equals, contract.CodeStaleGeneration)
	// A latest query waits for the successor, which no longer selects the file.
	c.Assert(check(session, inputs, name, accent), qt.Equals, contract.CodeNotReady)
}

// scannedInputs scans root as the manager does and returns the read authority
// of a generation built from that inventory.
func scannedInputs(t *testing.T, root string) *lineDirectiveInputs {
	t.Helper()
	options := watch.Options{Roots: []string{root}, FilterRoot: root}
	scan := options
	scan.MaxFiles, scan.MaxBytes, scan.MaxRegistrations = 1000, 1<<20, 1000
	inventory, err := watch.Scan(t.Context(), scan)
	qt.New(t).Assert(err, qt.IsNil)
	return newLineDirectiveInputs(options, inventory)
}
