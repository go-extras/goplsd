package supervisor

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/localipc"
)

func TestCheckRuntimeDirAllowsTheLongestSocketThatFits(t *testing.T) {
	separator := string(filepath.Separator)
	reserved := len(separator + epochPrefix + strings.Repeat("x", localipc.TempDirSuffixMax) + separator + socketName)
	allowed := maxSocketPath - reserved
	fits := strings.Repeat("r", allowed)

	for _, dir := range []string{fits, fits + separator} {
		if err := CheckRuntimeDir(dir); err != nil {
			t.Fatalf("CheckRuntimeDir(%d bytes) = %v", len(dir), err)
		}
	}
	err := CheckRuntimeDir(fits + "r")
	typed, ok := errors.AsType[*contract.Error](err)
	if !ok || typed.Data().Code != contract.CodeInvalidConfiguration {
		t.Fatalf("CheckRuntimeDir(one byte too long) = %v", err)
	}
	if message := typed.Data().Message; !strings.Contains(message, "at most "+strconv.Itoa(allowed)+" bytes") || strings.Contains(message, fits) {
		t.Fatalf("message = %q", message)
	}
}

func TestNewRefusesALongRuntimeDirBeforeCreatingIt(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, strings.Repeat("r", maxSocketPath))
	executable := filepath.Join(base, "gopls")
	_, err := New(Options{RuntimeDir: dir, Executable: executable, Manifest: executable + ".manifest.json", MaxBackends: 1})
	typed, ok := errors.AsType[*contract.Error](err)
	if !ok || typed.Data().Code != contract.CodeInvalidConfiguration || !strings.Contains(typed.Data().Message, "runtime directory path is too long") {
		t.Fatalf("New = %v", err)
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("runtime directory was created: %v", err)
	}
}
