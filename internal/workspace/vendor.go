package workspace

import (
	"context"
	"errors"
	"go/version"
	"os"
	"strings"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/safefs"
)

// automaticModuleMode follows the selected SDK's module/workspace marker
// rule. A vendor tree generated for the other mode is ignored by default;
// explicit -mod flags bypass this decision in Resolve.
func automaticModuleMode(ctx context.Context, vendorRoot, declaredGo string, workspace bool) (mode string, err error) {
	if declaredGo == "" || version.Compare("go"+declaredGo, "go1.14") < 0 {
		return "readonly", nil
	}
	if info, err := os.Stat(vendorRoot); err != nil || !info.IsDir() {
		return "readonly", nil
	}
	root, err := safefs.OpenRoot(vendorRoot)
	if err != nil {
		return "", failure(contract.CodeWorkspaceLoadFailed, err)
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	data, _, err := safefs.ReadFile(ctx, root, "modules.txt", commandLimit)
	if errors.Is(err, os.ErrNotExist) {
		data = nil
	} else if err != nil {
		return "", failure(contract.CodeWorkspaceLoadFailed, err)
	}
	// The Go command examines only the first line from a 512-byte prefix.
	// Read through safefs to reject special files and bound the full input.
	line, _, _ := strings.Cut(string(data[:min(len(data), 512)]), "\n")
	forWorkspace := false
	if annotations, ok := strings.CutPrefix(line, "## "); ok {
		for entry := range strings.SplitSeq(annotations, ";") {
			if strings.TrimSpace(entry) == "workspace" {
				forWorkspace = true
				break
			}
		}
	}
	if forWorkspace == workspace {
		return "vendor", nil
	}
	return "readonly", nil
}
