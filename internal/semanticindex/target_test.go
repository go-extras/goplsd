package semanticindex

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestOwnershipDuringTargetInitialization(t *testing.T) {
	engine := New(Config{Environment: []string{"GOARCH=amd64"}})
	initialized := make(chan error, 1)
	go func() {
		if err := engine.ownBuild(t.Context()); err != nil {
			initialized <- err
			return
		}
		err := engine.prepareTypeSizes(t.Context(), "")
		<-engine.buildSlot
		initialized <- err
	}()
	status := engine.Ownership()
	if err := <-initialized; err != nil {
		t.Fatal(err)
	}
	if status.DependencyDeclarationMemos != 0 || status.DependencyDeclarationSpans != 0 || status.DependencyCacheChargeBytes != 0 {
		t.Fatalf("unexpected dependency cache contents during initialization: %+v", status)
	}
}

func TestEngineUsesTargetTypeSizesAndCompilerExports(t *testing.T) {
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []struct {
		name, arch string
		bytes      int
		implicit   bool
	}{{"386", "386", 4, false}, {"arm64", "arm64", 8, false}, {"SDK-selected-386", "386", 4, true}} {
		t.Run(target.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.test/target\n\ngo 1.26.11\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			source := fmt.Sprintf(`package fixture
import (
    "math/bits"
    "unsafe"
)
var _ [%d]byte = [unsafe.Sizeof(uintptr(0))]byte{}
var _ [%d]byte = [bits.UintSize]byte{}
`, target.bytes, target.bytes*8)
			writeIndexedFile(t, root, source)
			environment := append(os.Environ(), "GOTOOLCHAIN=local", "GOENV=off", "GOWORK=off", "GOFLAGS=-mod=readonly",
				"GOOS=linux", "GOARCH="+target.arch, "CGO_ENABLED=0", "GOPROXY=off", "GOSUMDB=off")
			if target.implicit {
				config := filepath.Join(t.TempDir(), "go.env")
				if err := os.WriteFile(config, []byte("GOARCH="+target.arch+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				environment = append(environment, "GOARCH=", "GOENV="+config)
			}
			buildDependencies(t, environment, root)
			engine := New(Config{GoExecutable: goExe, BuildKey: "target-" + target.arch, Reuse: true,
				Layout: "postings", Environment: environment})
			result, err := engine.Attach(ctx, "checkout", root, nil)
			if err != nil {
				t.Fatalf("attach with the selected target: %v", err)
			}
			if result.Work.TypeChecks != 1 || result.Work.CompilerExportLoads == 0 {
				t.Fatalf("target fixture missed type checking or compiler exports: %+v", result.Work)
			}
			if target.implicit {
				var effective string
				for _, entry := range slices.Backward(engine.environment) {
					key, value, ok := strings.Cut(entry, "=")
					if ok && key == "GOARCH" {
						effective = value
						break
					}
				}
				if effective != target.arch {
					t.Fatalf("effective GOARCH is %q, want %q after SDK resolution", effective, target.arch)
				}
			}
		})
	}
}
