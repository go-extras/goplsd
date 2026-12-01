package workspace

import (
	"context"
	"debug/buildinfo"
	"encoding/json"
	"errors"
	"go/version"
	"os"
	"path/filepath"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/safefs"
)

type sdkEvidence struct {
	program, name, path, root, version string
	executable, defaults               string
}

// captureSDK accepts a direct cmd/go executable in its own SDK. A launcher or
// SDK whose default environment cannot be verified uses ordinary resolution.
func captureSDK(ctx context.Context, program, name, path string) (evidence *sdkEvidence) {
	bin := filepath.Dir(program)
	sdkRoot := filepath.Dir(bin)
	if filepath.Base(bin) != "bin" || !hasSDKTools(sdkRoot) {
		return nil
	}
	root, err := safefs.OpenRoot(bin)
	if err != nil {
		return nil
	}
	defer func() {
		if err := root.Close(); err != nil {
			evidence = nil
		}
	}()
	file, _, err := safefs.OpenRegular(root, filepath.Base(program))
	if err != nil {
		return nil
	}
	info, err := buildinfo.Read(file)
	if errors.Join(err, file.Close()) != nil || !directGoCommand(info) {
		return nil
	}
	executable, err := fileDigest(ctx, program, 256<<20)
	if err != nil {
		return nil
	}
	sdk := &sdkEvidence{program: program, name: name, path: path, root: sdkRoot, version: info.GoVersion, executable: executable}
	sdk.defaults, err = sdkDefaults(ctx, sdk.root)
	if err != nil {
		return nil
	}
	return sdk
}

func directGoCommand(info *buildinfo.BuildInfo) bool {
	language := version.Lang(info.GoVersion)
	if info.Path != "cmd/go" || language != "go1.26" && language != "go1.27" {
		return false
	}
	var trimmed, static, standard bool
	for _, setting := range info.Settings {
		switch setting.Key {
		case "-trimpath":
			trimmed = setting.Value == "true"
		case "CGO_ENABLED":
			static = setting.Value == "0"
		case "-compiler":
			standard = setting.Value == "gc"
		}
	}
	// A trimpath Go command derives GOROOT from the executable and pkg/tool,
	// independent of any build-time directory or alias.
	return trimmed && static && standard
}

func hasSDKTools(root string) bool {
	info, err := os.Stat(filepath.Join(root, "pkg", "tool"))
	return err == nil && info.IsDir()
}

func sdkDefaults(ctx context.Context, root string) (string, error) {
	digest, err := fileDigest(ctx, filepath.Join(root, "go.env"), commandLimit)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return digest, err
}

func (s sdkEvidence) sameDefaults(ctx context.Context) bool {
	digest, err := sdkDefaults(ctx, s.root)
	return err == nil && digest == s.defaults
}

type resolutionEvidence struct {
	owner                        *Resolver
	sdk                          sdkEvidence
	backend, projectRoot, config string
	moduleDigest, vendorGo       string
	automaticVendor              bool
	gitAnchor                    gitAnchorEvidence
}

func configDigest(config project.Config) string {
	data, err := json.Marshal(config)
	if err != nil {
		return ""
	}
	return hashStrings(string(data))
}

// Revalidate checks an existing binding. The direct-build path avoids Go
// subprocesses while still observing the toolchain and go.mod by content.
// Unproven cases use the same resolution and errors as a fresh selection.
func (r *Resolver) Revalidate(ctx context.Context, p project.Project, previous Context, backend string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if p.ID != previous.ProjectID || p.Revision != previous.ProjectRevision {
		return failure(contract.CodeStaleGeneration, nil)
	}
	if evidence := previous.evidence; evidence != nil && evidence.owner == r && evidence.backend == backend && evidence.matches(ctx, p, previous) {
		return nil
	}
	resolved, err := r.Resolve(ctx, p, previous.Root, previous.Profile.Name, backend)
	if err != nil {
		return err
	}
	if resolved.ID != previous.ID {
		return failure(contract.CodeStaleGeneration, nil)
	}
	return nil
}

func (e *resolutionEvidence) matches(ctx context.Context, p project.Project, previous Context) bool {
	if e.config == "" || configDigest(p.Config) != e.config || p.ResolvedRoot != e.projectRoot {
		return false
	}
	root, err := project.CanonicalPath(previous.Root)
	if err != nil || root != previous.Root {
		return false
	}
	if !e.gitAnchor.checkoutCurrent(ctx, e.owner, p, previous.Checkout, root) &&
		!e.checkoutCurrent(ctx, p, previous.Checkout, root) {
		return false
	}
	program, err := executablePath(e.sdk.name, map[string]string{"PATH": e.sdk.path})
	if err != nil || program != e.sdk.program || !hasSDKTools(e.sdk.root) || !e.sdk.sameDefaults(ctx) {
		return false
	}
	digest, err := fileDigest(ctx, program, 256<<20)
	if err != nil || digest != e.sdk.executable {
		return false
	}
	digest, err = fileDigest(ctx, filepath.Join(root, "go.mod"), commandLimit)
	if err != nil || digest != e.moduleDigest {
		return false
	}
	if e.automaticVendor {
		mode, err := automaticModuleMode(ctx, filepath.Join(root, "vendor"), e.vendorGo, false)
		if err != nil || mode != "readonly" {
			return false
		}
	}
	return ctx.Err() == nil
}

func (e *resolutionEvidence) checkoutCurrent(ctx context.Context, p project.Project, previous Checkout, root string) bool {
	checkouts, err := e.owner.discover(ctx, p, checkoutScope{target: root, includeNested: true})
	if err != nil {
		return false
	}
	selected := deepestCheckout(checkouts, root)
	if selected == nil || !selected.Available || selected.ID != previous.ID || selected.Generation != previous.Generation {
		return false
	}
	for _, checkout := range checkouts {
		if checkout.ID != selected.ID && checkout.Root != selected.Root && Contains(selected.Root, checkout.Root) {
			return false
		}
	}
	return true
}
