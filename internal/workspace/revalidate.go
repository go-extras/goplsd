package workspace

import (
	"context"
	"debug/buildinfo"
	"encoding/json"
	"errors"
	"go/version"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/safefs"
)

const sdkExecutableLimit = 256 << 20

type sdkEvidence struct {
	program, name, path, root, version string
	executable, defaults               string
	executableProof, defaultsProof     fileStateProof
}

type fileStateProof struct {
	path     string
	size     int64
	modified time.Time
	digest   string
	missing  bool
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
	executable, executableProof, err := captureFileState(ctx, program, sdkExecutableLimit, false)
	if err != nil {
		return nil
	}
	sdk := &sdkEvidence{program: program, name: name, path: path, root: sdkRoot, version: info.GoVersion,
		executable: executable, executableProof: executableProof}
	sdk.defaults, sdk.defaultsProof, err = captureFileState(ctx, filepath.Join(sdk.root, "go.env"), commandLimit, true)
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

func (s sdkEvidence) sameInputs(ctx context.Context) bool {
	return s.executableProof.matches(ctx, sdkExecutableLimit) && s.defaultsProof.matches(ctx, commandLimit)
}

func captureFileState(ctx context.Context, path string, limit int64, optional bool) (string, fileStateProof, error) {
	before, err := os.Stat(path)
	if optional && errors.Is(err, os.ErrNotExist) {
		proof := fileStateProof{path: path, missing: true}
		return hashStrings(path, "missing"), proof, nil
	}
	if err != nil {
		return "", fileStateProof{}, err
	}
	if !before.Mode().IsRegular() || before.Size() > limit {
		return "", fileStateProof{}, errors.New("file is not a bounded regular input")
	}
	proof := fileStateProof{path: path, size: before.Size(), modified: before.ModTime()}
	if time.Since(before.ModTime()) < 2*time.Second {
		proof.digest, err = fileDigest(ctx, path, limit)
		if err != nil {
			return "", fileStateProof{}, err
		}
	}
	after, err := os.Stat(path)
	if err != nil || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		return "", fileStateProof{}, errors.New("file changed while its state was captured")
	}
	// Retain the identity of a mature file while using the young-file digest
	// only to validate the proof. Aging must not change a context's identity.
	identity := hashStrings(path, strconv.FormatInt(proof.size, 10), strconv.FormatInt(proof.modified.UnixNano(), 10), "")
	return identity, proof, nil
}

func (p fileStateProof) matches(ctx context.Context, limit int64) bool {
	if err := ctx.Err(); err != nil {
		return false
	}
	info, err := os.Stat(p.path)
	if p.missing {
		return errors.Is(err, os.ErrNotExist)
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() != p.size || !info.ModTime().Equal(p.modified) {
		return false
	}
	if time.Since(info.ModTime()) >= 2*time.Second {
		return true
	}
	if p.digest == "" {
		return false
	}
	digest, err := fileDigest(ctx, p.path, limit)
	return err == nil && digest == p.digest
}

type resolutionEvidence struct {
	owner                        *Resolver
	sdk                          sdkEvidence
	git                          *gitEvidence
	backend, projectRoot, config string
}

func configDigest(config project.Config) string {
	data, err := json.Marshal(config)
	if err != nil {
		return ""
	}
	return hashStrings(string(data))
}

// Revalidate checks an existing binding. A retained binding rechecks project
// registration and physical worktree membership only. The manager observes
// go.mod, go.sum, go.work and source roots on every semantic request; SDK and
// dependency state are intentionally rechecked only when attaching a context
// or resolving a changed build configuration.
func (r *Resolver) Revalidate(ctx context.Context, p project.Project, previous Context, backend string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if p.ID != previous.ProjectID || p.Revision != previous.ProjectRevision {
		return failure(contract.CodeStaleGeneration, nil)
	}
	if evidence := previous.evidence; evidence != nil && evidence.owner == r && evidence.backend == backend && evidence.matches(ctx, p, previous) {
		return nil
	}
	resolve := r.Resolve
	if previous.indexedWorkspace {
		resolve = r.ResolveIndexed
	} else if previous.session {
		resolve = r.ResolveSession
	}
	resolved, err := resolve(ctx, p, previous.Root, previous.Profile.Name, backend)
	if err != nil {
		return err
	}
	if resolved.ID != previous.ID || resolved.workspaceUsesSibling != previous.workspaceUsesSibling {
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
	var checkouts []Checkout
	if e.git != nil {
		checkouts, _ = e.git.checkouts(ctx, p, root)
	}
	if checkouts == nil {
		checkouts, err = e.owner.discover(ctx, p, checkoutScope{target: root, includeNested: true, warmBinding: true})
	}
	if err != nil {
		return false
	}
	selected := deepestCheckout(checkouts, root)
	if selected == nil || !selected.Available || selected.ID != previous.Checkout.ID || selected.Generation != previous.Checkout.Generation {
		return false
	}
	// A context with evidence has no permitted edit roots.
	if !slices.Equal(previous.EditRoots, []string{ownRepository(selected.Root, root, previous.Modules)}) {
		return false
	}
	var filters []string
	if raw := previous.Profile.Settings["directoryFilters"]; raw != nil {
		if err := json.Unmarshal(raw, &filters); err != nil {
			return false
		}
	}
	return slices.Equal(previous.exclusions(checkouts, filters), previous.ExcludedRoots) && ctx.Err() == nil
}
