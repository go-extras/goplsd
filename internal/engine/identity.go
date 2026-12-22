package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sync"

	"golang.org/x/tools/gopls/goplsdengine"

	"github.com/go-extras/goplsd/internal/safefs"
)

// Identity binds workspace profiles and saved index keys to this broker
// build. All sessions in the process must see the same value after an update.
func Identity() string { return processIdentity() }

var processIdentity = sync.OnceValue(func() string {
	exe, err := os.Executable()
	if err != nil {
		exe = ""
	}
	return coreIdentity() + ":" + runtime.Version() + ":" + binaryIdentity(exe, goplsdengine.UseExecutableHash)
})

func binaryIdentity(exe string, bind func([32]byte) bool) string {
	// Match the installer's 300 MiB executable limit. An unreadable or
	// replaced executable must not make unrelated builds share an index.
	if filepath.IsAbs(exe) {
		root, err := safefs.OpenRoot(filepath.Dir(exe))
		if err == nil {
			digest, _, err := safefs.HashFile(context.Background(), root, filepath.Base(exe), 300<<20)
			// Supply exactly the bytes verified for this identity. If the
			// file cache has already selected another key, keep saved
			// index keys local to this process.
			if root.Close() == nil && err == nil && bind(digest) {
				return "sha256:" + hex.EncodeToString(digest[:])
			}
		}
	}
	return "process:" + rand.Text()
}

func coreIdentity() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "embedded"
	}
	return coreModuleIdentity(info.Deps)
}

func coreModuleIdentity(deps []*debug.Module) string {
	for _, dep := range deps {
		if dep.Path != "golang.org/x/tools/gopls" {
			continue
		}
		if dep.Replace != nil {
			if dep.Replace.Version == "" || dep.Replace.Version == "(devel)" {
				return "embedded" // A local replacement's path is private.
			}
			dep = dep.Replace
		}
		return "embedded:" + dep.Path + "@" + dep.Version
	}
	return "embedded"
}

// Identity names this factory's engine; see the package-level Identity.
func (f *Factory) Identity() string { return Identity() }
