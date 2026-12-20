package semanticindex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/go-extras/goplsd/internal/gocommandguard"
	"github.com/go-extras/goplsd/internal/golaunch"
	"github.com/go-extras/goplsd/internal/safefs"
	"github.com/go-extras/goplsd/internal/watch"
)

type module struct {
	Path, Version, Dir, GoMod, GoVersion string
	Main                                 bool
	Replace                              *module
}

type packageInput struct {
	Name, ImportPath, ForTest, Dir string
	Export                         string
	DepOnly, Incomplete            bool
	GoFiles, CgoFiles              []string
	EmbedFiles, SFiles             []string
	EmbedPatterns                  []string
	SysoFiles, Imports             []string
	ImportMap                      map[string]string
	Module                         *module
	Error                          *struct{ Err string }
	DepsErrors                     []struct{ Err string }
	// ExportPending marks a dependency outside the workspace whose compiler
	// export a discovery did not list; see compilerExportList.
	ExportPending bool `json:",omitempty"`
}

type source struct {
	name string
	data []byte
	path string // Nonempty when the data still needs to be read for analysis.
}

type inputKey struct {
	Name, Digest string
	GoSource     bool
}

type packageKeyInputs struct {
	Toolchain, Namespace, Name, ImportPath, PackagePath, ForTest, Directory string
	DependencyOnly                                                          bool
	Module                                                                  *moduleKey
	Tags                                                                    []string
	Files                                                                   []inputKey
	ImportMap                                                               map[string]string
}

type packageVersion struct {
	identity     packageKeyInputs
	dependencies json.RawMessage
	input        packageInput
	key          string
	local        string
	sources      []source
	// files is the syntax of sources when it was parsed ahead of the check.
	files []*ast.File
	// observed reports whether the checkout inventory covers the package; see
	// Workspace.observes.
	observed bool
}

// Work records the verified inputs and analysis performed for one publication.
type Work struct {
	MetadataJobs         int   `json:"metadataJobs"`
	MetadataMatches      int   `json:"metadataMatches"`
	MetadataReuses       int   `json:"metadataReuses"`
	SpeculativeReuses    int   `json:"speculativeMetadataReuses"`
	ExternalInputBorrows int   `json:"externalInputBorrows"`
	ExternalReuses       int   `json:"externalObservationReuses"`
	LogicalBytesRead     int64 `json:"logicalBytesRead"`
	ObservedKeyBytes     int64 `json:"observedKeyBytes"`
	ExternalBytes        int64 `json:"externalBytes"`
	ExternalHashedBytes  int64 `json:"externalHashedBytes"`
	BytesHashed          int64 `json:"bytesHashed"`
	Parses               int   `json:"parseActions"`
	TypeChecks           int   `json:"typeCheckActions"`
	CompilerExportLoads  int   `json:"compilerExportLoads"`
	CompilerExportBytes  int64 `json:"compilerExportBytes"`
	// StoredGraphs counts first discoveries whose inventory started from the
	// graph a store held and go list confirmed; StoredGraphMisses those
	// where go list returned another graph.
	StoredGraphs      int `json:"storedGraphs"`
	StoredGraphMisses int `json:"storedGraphMisses"`
	// ExportsDeferred counts discoveries that listed packages without their
	// compiler exports, and ExportsListed the lists that then found them.
	ExportsDeferred int `json:"compilerExportsDeferred"`
	ExportsListed   int `json:"compilerExportsListed"`
	// ExportsUncached counts, in each export listing, the packages outside
	// the workspace that could load from compiler exports but that the
	// listing skipped, because the build cache did not hold their exports or
	// those of their imports. A build restores such a package from the store
	// or checks it from source; the count does not say which.
	ExportsUncached int `json:"compilerExportsUncached"`
	Hits            int `json:"cacheHits"`
	Misses          int `json:"cacheMisses"`
	// Store counts cover memory misses looked up in a persister's store. A
	// store hit is also counted in Hits.
	StoreHits   int `json:"storeHits"`
	StoreMisses int `json:"storeMisses"`
	StoreErrors int `json:"storeErrors"`
	// RecentHits counts packages found among the artifacts that an engine
	// without a persister kept after pruning them. They are also counted
	// in Hits.
	RecentHits  int              `json:"recentHits"`
	FactBytes   int64            `json:"encodedFactBytes"`
	SerialBytes int64            `json:"serializedBytes"`
	StageNanos  map[string]int64 `json:"stageNanos"`
	MissReasons map[string]int   `json:"missReasons"`
}

// graphDigest identifies the ordered metadata from the qualified Go command.
// It includes checkout-specific paths and every field consumed by the builder.
func graphDigest(order []packageInput) ([sha256.Size]byte, error) {
	hash := sha256.New()
	encoder := json.NewEncoder(hash)
	for _, input := range order {
		if err := encoder.Encode(input); err != nil {
			return [sha256.Size]byte{}, err
		}
	}
	return [sha256.Size]byte(hash.Sum(nil)), nil
}

func (m *Work) elapsed(stage string, start time.Time) {
	m.StageNanos[stage] += time.Since(start).Nanoseconds()
}

func (m *Work) digest(data []byte) string {
	start := time.Now()
	m.BytesHashed += int64(len(data))
	sum := sha256.Sum256(data)
	key := hex.EncodeToString(sum[:])
	m.elapsed("sha256-and-encoding", start)
	return key
}

func logical(root, path string) string {
	name, err := filepath.Rel(root, path)
	if err == nil && filepath.IsLocal(name) {
		return filepath.ToSlash(name)
	}
	return "external:" + filepath.ToSlash(path)
}

type limitedOutput struct {
	buffer   bytes.Buffer
	max      int64
	exceeded bool
	truncate bool
}

func (w *limitedOutput) Write(data []byte) (int, error) {
	if w.max > 0 && int64(len(data)) > w.max-int64(w.buffer.Len()) {
		if w.truncate {
			_, _ = w.buffer.Write(data[:max(0, w.max-int64(w.buffer.Len()))])
			return len(data), nil
		}
		w.exceeded = true
		return 0, ErrInputBudget
	}
	return w.buffer.Write(data)
}

// packageOrder lists the package graph of root. Go compiles no workspace
// package for it; the index checks those from source, as gopls does. With
// exports, a second go list reports the compiler exports of the
// dependencies outside the workspace whose imports stay outside, which takes
// it a check of the build cache for those packages only, unless cached already
// says which of them the cache holds; without, they are marked ExportPending. Every other package outside the workspace is checked
// from source after the packages it imports.
func packageOrder(ctx context.Context, goPath, root string, environment, tags []string, tests bool, maxBytes int64, stats *Work,
	workspace Workspace, observed map[string]watch.Fingerprint, exports bool, cached map[string]bool,
) (_ []packageInput, resultErr error) {
	start := time.Now()
	defer stats.elapsed("metadata-load", start)
	stats.MetadataJobs++
	filtered := workspace.filtered()
	flags, environment, cleanup, err := listingFlags(ctx, environment, tags, workspace)
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, cleanup()) }()
	var patterns []string
	if workspace.File == "" {
		patterns = append(patterns, "./...")
	} else {
		paths := workspace.ModuleRoots
		if len(workspace.ModulePaths) != 0 {
			paths = workspace.ModulePaths
		}
		for _, dir := range paths {
			if !filepath.IsAbs(dir) || strings.Contains(dir, "...") {
				return nil, errors.New("workspace module directory cannot be selected exactly")
			}
			patterns = append(patterns, filepath.Join(dir, "..."))
		}
	}
	arguments := append([]string{"list", "-deps", "-json=" + graphFields}, flags...)
	if tests {
		arguments = append(arguments, "-test")
	}
	arguments = append(arguments, patterns...)
	stdout, err := runGoList(ctx, goPath, root, environment, arguments, maxBytes, stats, "go-list-command")
	if err != nil {
		return nil, err
	}
	decodeStart := time.Now()
	decoded := false
	defer func() {
		if !decoded {
			stats.elapsed("metadata-decode", decodeStart)
		}
	}()
	order, err := readPackageOrder(stdout, filtered)
	if err != nil {
		return nil, err
	}
	var vendorAlias string
	if workspace.VendorRoot != "" {
		if err := workspace.verifyVendorModulePaths(); err != nil {
			return nil, err
		}
		owner := root
		if workspace.File != "" {
			owner = filepath.Dir(workspace.File)
		}
		if path := filepath.Join(owner, "vendor"); !sameModuleDirectory(path, workspace.VendorRoot) {
			vendorAlias = path
		}
	}
	if len(workspace.ModulePaths) != 0 || vendorAlias != "" {
		for i := range order {
			pkg := &order[i]
			pkg.Dir = workspace.canonicalGoPath(pkg.Dir, vendorAlias)
			for module := pkg.Module; module != nil; module = module.Replace {
				module.Dir = workspace.canonicalGoPath(module.Dir, vendorAlias)
				module.GoMod = workspace.canonicalGoPath(module.GoMod, vendorAlias)
			}
		}
	}
	if tests {
		order = navigationPackageOrder(order)
	}
	if filtered {
		order, err = filterWorkspacePackages(order, workspace, observed)
		if err != nil {
			return nil, err
		}
	}
	for i := range order {
		pkg := &order[i]
		if workspace.VendorRoot != "" {
			// The package loader can report declarations for replacements even
			// when the selected source and metadata come from vendor.
			for module := pkg.Module; module != nil; module = module.Replace {
				if !module.Main {
					module.GoMod = ""
				}
			}
		}
		if workspace.File != "" {
			if !pkg.DepOnly && (pkg.Module == nil || !pkg.Module.Main) {
				return nil, ErrInputsChanged
			}
			if pkg.Module != nil && pkg.Module.Main && !slices.ContainsFunc(workspace.ModuleRoots, func(dir string) bool {
				return sameModuleDirectory(dir, pkg.Module.Dir)
			}) {
				return nil, ErrInputsChanged
			}
		}
	}
	stats.elapsed("metadata-decode", decodeStart)
	decoded = true
	targets := compilerExportTargets(func(path string) bool { return workspace.observes(root, path) }, order)
	if !exports {
		for _, indexes := range targets {
			for _, i := range indexes {
				order[i].ExportPending = true
			}
		}
		return order, nil
	}
	listing := exportFileListing{goPath: goPath, root: root, environment: environment, flags: flags, maxBytes: maxBytes, stats: stats,
		inCache: cached, canonical: func(path string) string { return path }}
	if len(workspace.ModulePaths) != 0 || vendorAlias != "" {
		listing.canonical = func(path string) string { return workspace.canonicalGoPath(path, vendorAlias) }
	}
	if err := listing.run(ctx, order, targets); err != nil {
		return nil, err
	}
	return order, nil
}

// filtered reports whether the workspace leaves out some of the packages that
// its patterns match.
func (w Workspace) filtered() bool { return w.FilterDirectories || len(w.ExcludedRoots) != 0 }

// listingFlags returns the flags and the environment that every go list
// command of a discovery shares. The caller calls cleanup after the last one.
func listingFlags(ctx context.Context, environment, tags []string, workspace Workspace) (flags, env []string, cleanup func() error, _ error) {
	// Go lists the dependencies of each main package with a default.pgo
	// profile once more, as "path [main]", when it builds several main
	// packages. Those variants have the same types; gopls does not load them
	// either (golang/go#60456). Both listings must agree on the graph.
	flags = []string{"-pgo=off", "-tags=" + strings.Join(tags, ",")}
	if workspace.filtered() {
		flags = append(flags, "-e")
	}
	if workspace.File == "" {
		return flags, environment, func() error { return nil }, nil
	}
	env = append(slices.Clone(environment), "GOWORK="+workspace.File)
	overlay, cleanup, err := gocommandguard.WorkspaceChecksumOverlay(ctx, "", env)
	if err != nil {
		return nil, nil, nil, err
	}
	return append(flags, "-overlay="+overlay), env, cleanup, nil
}

// graphFields are the fields of the graph listing.
const graphFields = "Name,ImportPath,ForTest,Dir,DepOnly,Incomplete,GoFiles,CgoFiles,EmbedFiles,EmbedPatterns,SFiles,SysoFiles,Imports,ImportMap,Module,Error,DepsErrors"

// exportFields are the fields of an export listing: the export file, and
// what identifies the package in the graph listing.
const exportFields = "Name,ImportPath,Export,Dir,GoFiles,CgoFiles,EmbedFiles,EmbedPatterns,SFiles,SysoFiles,Imports,ImportMap,Module,Incomplete,Error,DepsErrors"

// compilerExportTargets returns, by import path, the positions in order of
// the packages to load from compiler exports: dependency-only packages
// outside the observed source directories whose imports, even
// indirectly, are such packages too. An export for any other package would
// make Go compile the workspace packages it reaches whenever their source or
// checkout path is new to the build cache. So an outside package that imports
// a workspace package, a test variant built for a workspace package's tests,
// and their importers are checked from source instead. Go has no export for
// unsafe; the checker provides it.
func compilerExportTargets(observed func(string) bool, order []packageInput) map[string][]int {
	// Go emits dependencies before their importers.
	fromSource := make(map[string]bool)
	targets := make(map[string][]int)
	for i, pkg := range order {
		source := !pkg.DepOnly || observed(pkg.Dir) ||
			pkg.ForTest != "" || strings.Contains(pkg.ImportPath, " ")
		for _, path := range pkg.Imports {
			source = source || fromSource[path]
		}
		if source {
			fromSource[pkg.ImportPath] = true
			continue
		}
		if pkg.ImportPath != "unsafe" {
			targets[pkg.ImportPath] = append(targets[pkg.ImportPath], i)
		}
	}
	return targets
}

// exportFileListing lists the compiler export files of the targets of a
// package graph.
type exportFileListing struct {
	goPath, root string
	environment  []string
	flags        []string
	maxBytes     int64
	stats        *Work
	// inCache is the answer of an earlier fresh, or nil to ask Go now.
	inCache   map[string]bool
	canonical func(string) string
}

// run sets the export file of each target in order whose export the build
// cache already holds. The other targets keep no export and are checked from
// source, as gopls checks every package: listing their exports would make
// Go compile them, which takes longer than checking their types when the
// module cache or the build cache is new.
func (l exportFileListing) run(ctx context.Context, order []packageInput, targets map[string][]int) error {
	if len(targets) == 0 {
		return nil
	}
	cached, err := l.cached(ctx, order, targets)
	if err != nil || len(cached) == 0 {
		return err
	}
	return l.assign(ctx, l.commands([]string{"list", "-deps", "-export", "-json=" + exportFields}, order, cached), order, cached)
}

// commands returns the go commands that list targets with the given
// leading arguments. Listing the targets that no other target imports, with
// their dependencies, covers all of them and nothing else. A workspace
// package's imports are not enough: discovery drops generated test mains but
// keeps the packages that only they import.
func (l exportFileListing) commands(leading []string, order []packageInput, targets map[string][]int) [][]string {
	roots := maps.Clone(targets)
	for _, indexes := range targets {
		for _, path := range order[indexes[0]].Imports {
			delete(roots, path)
		}
	}
	var commands [][]string
	for _, batch := range argumentBatches(slices.Sorted(maps.Keys(roots)), maxArgumentBytes) {
		arguments := append(slices.Clone(leading), l.flags...)
		commands = append(commands, append(arguments, batch...))
	}
	return commands
}

// cached returns the targets whose compiler exports the build cache holds.
func (l exportFileListing) cached(ctx context.Context, order []packageInput, targets map[string][]int) (map[string][]int, error) {
	inCache := l.inCache
	if inCache == nil {
		var err error
		if inCache, err = l.fresh(ctx, order, targets); err != nil {
			return nil, err
		}
	}
	cached := cachedTargets(order, targets, inCache)
	l.stats.ExportsUncached += len(targets) - len(cached)
	return cached, nil
}

// cachedTargets returns the targets that are in the build cache together with
// every target they import. A package whose imports are stale is stale too.
func cachedTargets(order []packageInput, targets map[string][]int, inCache map[string]bool) map[string][]int {
	cached := make(map[string][]int, len(targets))
	// Go emits dependencies before their importers.
	for _, pkg := range order {
		indexes, ok := targets[pkg.ImportPath]
		if !ok || !inCache[pkg.ImportPath] {
			continue
		}
		if !slices.ContainsFunc(pkg.Imports, func(path string) bool {
			_, target := targets[path]
			_, built := cached[path]
			return target && !built
		}) {
			cached[pkg.ImportPath] = indexes
		}
	}
	return cached
}

// fresh reports the packages that Go would not compile to build the targets.
// Go reports a package stale when building it would run the compiler, and
// decides that from the build cache without compiling anything. A target that
// the command does not list is treated as stale, and the export listing never
// sees it.
func (l exportFileListing) fresh(ctx context.Context, order []packageInput, targets map[string][]int) (map[string]bool, error) {
	inCache := make(map[string]bool, len(targets))
	// A package's build ID covers its embedded files, which go list resolves
	// only when the query asks for them; without them every package that
	// embeds a file, and every importer of one, looks stale.
	for _, arguments := range l.commands([]string{"list", "-deps", "-json=ImportPath,Stale,EmbedFiles"}, order, targets) {
		stdout, err := runGoList(ctx, l.goPath, l.root, l.environment, arguments, l.maxBytes, l.stats, "go-list-stale")
		if err != nil {
			return nil, err
		}
		decoder := json.NewDecoder(stdout)
		for {
			var pkg struct {
				ImportPath string
				Stale      bool
			}
			err := decoder.Decode(&pkg)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, err
			}
			// Two batches can list the same package; both must find it fresh.
			earlier, listed := inCache[pkg.ImportPath]
			inCache[pkg.ImportPath] = !pkg.Stale && (earlier || !listed)
		}
	}
	return inCache, nil
}

// assign runs the commands and sets the export file of the targets they
// list. The graph and the export files come from separate commands, and the
// package graph may change between them, so every target must be listed as
// the graph listed it. The external witness scanned after discovery binds
// both to the published inputs. Errors fail as they would in the graph
// listing.
func (l exportFileListing) assign(ctx context.Context, commands [][]string, order []packageInput, targets map[string][]int) error {
	listed := make(map[int]bool)
	for _, arguments := range commands {
		stdout, err := runGoList(ctx, l.goPath, l.root, l.environment, arguments, l.maxBytes, l.stats, "go-list-export")
		if err != nil {
			return err
		}
		decoder := json.NewDecoder(stdout)
		for {
			var pkg packageInput
			err := decoder.Decode(&pkg)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return err
			}
			for _, i := range targets[pkg.ImportPath] {
				if !l.sameIdentity(order[i], pkg) {
					return ErrInputsChanged
				}
				if err := validatePackageInput(pkg); err != nil {
					return err
				}
				order[i].Export = pkg.Export
				listed[i] = true
			}
		}
	}
	for _, indexes := range targets {
		for _, i := range indexes {
			if !listed[i] {
				return ErrInputsChanged
			}
		}
	}
	return nil
}

// sameIdentity reports whether an export listing describes pkg as the graph
// listing did: its directory, module chain with go versions, selected files,
// and imports. Go sets DepOnly by the command line, so it does not count.
func (l exportFileListing) sameIdentity(graph, listed packageInput) bool {
	if graph.Name != listed.Name || graph.Dir != l.canonical(listed.Dir) ||
		!slices.Equal(graph.Imports, listed.Imports) || !maps.Equal(graph.ImportMap, listed.ImportMap) {
		return false
	}
	for _, files := range [][2][]string{
		{graph.GoFiles, listed.GoFiles}, {graph.CgoFiles, listed.CgoFiles}, {graph.EmbedFiles, listed.EmbedFiles},
		{graph.EmbedPatterns, listed.EmbedPatterns}, {graph.SFiles, listed.SFiles}, {graph.SysoFiles, listed.SysoFiles},
	} {
		if !slices.Equal(files[0], files[1]) {
			return false
		}
	}
	a, b := graph.Module, listed.Module
	for a != nil && b != nil {
		// The go directive sets the language version of the module's packages.
		if a.Path != b.Path || a.Version != b.Version || a.GoVersion != b.GoVersion || a.Dir != l.canonical(b.Dir) {
			return false
		}
		a, b = a.Replace, b.Replace
	}
	return a == nil && b == nil
}

// maxArgumentBytes keeps one go list command line well under the 32 KiB
// limit of a Windows command line.
const maxArgumentBytes = 16 << 10

// argumentBatches splits arguments into groups whose lengths, with a
// separator each, stay within limit. An argument longer than limit is a
// group of its own.
func argumentBatches(arguments []string, limit int) [][]string {
	var batches [][]string
	var batch []string
	size := 0
	for _, argument := range arguments {
		if len(batch) != 0 && size+len(argument)+1 > limit {
			batches = append(batches, batch)
			batch, size = nil, 0
		}
		batch = append(batch, argument)
		size += len(argument) + 1
	}
	if len(batch) != 0 {
		batches = append(batches, batch)
	}
	return batches
}

// runGoList runs go with arguments in root and returns its output.
func runGoList(ctx context.Context, goPath, root string, environment, arguments []string, maxBytes int64, stats *Work, stage string) (*bytes.Buffer, error) {
	// #nosec G204 -- Callers verify the Go SDK executable; package metadata is queried with explicit arguments and no shell.
	command := exec.CommandContext(ctx, goPath, arguments...)
	command.Dir = root
	command.Env = environment
	commandStart := time.Now()
	var stdout = limitedOutput{max: maxBytes}
	// A dry run prints the commands it would execute. Drain the output but
	// bound retained diagnostics just like any other Go command.
	var stderr = limitedOutput{max: 8192, truncate: slices.Contains(arguments, "-n")}
	command.Stdout, command.Stderr = &stdout, &stderr
	command.WaitDelay = time.Second
	err := golaunch.Run(ctx, command)
	stats.elapsed(stage, commandStart)
	if err != nil {
		if cancelled := ctx.Err(); cancelled != nil {
			return nil, cancelled
		}
		if stdout.exceeded {
			return nil, ErrInputBudget
		}
		if _, ok := errors.AsType[*exec.ExitError](err); ok {
			detail := strings.TrimSpace(stderr.buffer.String())
			return nil, gocommandguard.PackageLoadError(detail, fmt.Errorf("go list: %w: %s", err, detail))
		}
		return nil, fmt.Errorf("go list: %w", err)
	}
	return &stdout.buffer, nil
}

// Verify the alias-to-root mapping before applying it to Go's package paths
// and again before publishing, including when discovery reuses metadata.
func (w Workspace) verifyVendorModulePaths() error {
	if w.VendorRoot == "" {
		return nil
	}
	for i, path := range w.ModulePaths {
		root := w.ModuleRoots[i]
		if sameModuleDirectory(path, root) {
			continue
		}
		actual, err := filepath.EvalSymlinks(path)
		if err != nil || !sameModuleDirectory(actual, root) {
			return ErrInputsChanged
		}
	}
	return nil
}

// Go reports literal workspace and vendor paths. Inventory and artifact
// identities use the physical source roots resolved at attachment.
func (w Workspace) canonicalGoPath(path, vendorAlias string) string {
	if vendorAlias != "" && watch.Within(vendorAlias, path) {
		return rebasePath(vendorAlias, w.VendorRoot, path)
	}
	best := -1
	for i, dir := range w.ModulePaths {
		if watch.Within(dir, path) && (best < 0 || len(dir) > len(w.ModulePaths[best])) {
			best = i
		}
	}
	if best >= 0 && w.ModulePaths[best] != w.ModuleRoots[best] {
		return rebasePath(w.ModulePaths[best], w.ModuleRoots[best], path)
	}
	return path
}

func sameModuleDirectory(left, right string) bool {
	return watch.Within(left, right) && watch.Within(right, left)
}

// navigationPackageOrder drops only the generated test-main packages. The
// ordinary package plus its augmented internal-test and external-test variants
// retain distinct ImportPath identities. Test-main source lives in GOCACHE and
// has no user navigation locations of its own.
func navigationPackageOrder(order []packageInput) []packageInput {
	testMains := make(map[string]struct{})
	for _, pkg := range order {
		if pkg.ForTest != "" {
			testMains[pkg.ForTest+".test"] = struct{}{}
		}
	}
	result := order[:0]
	for _, pkg := range order {
		if _, generated := testMains[pkg.ImportPath]; generated && pkg.ForTest == "" {
			continue
		}
		result = append(result, pkg)
	}
	return result
}

func packagePath(pkg packageInput) (string, error) {
	if pkg.ForTest == "" {
		return pkg.ImportPath, nil
	}
	path, suffix, ok := strings.Cut(pkg.ImportPath, " [")
	if !ok || path == "" || suffix != pkg.ForTest+".test]" {
		return "", fmt.Errorf("unsupported test variant identity %q", pkg.ImportPath)
	}
	if path == pkg.ForTest {
		return pkg.ForTest, nil
	}
	return path, nil
}

func decodePackageOrder(input io.Reader) ([]packageInput, error) {
	return readPackageOrder(input, false)
}

func readPackageOrder(input io.Reader, partial bool) ([]packageInput, error) {
	decoder := json.NewDecoder(input)
	var packages []packageInput
	for {
		var pkg packageInput
		err := decoder.Decode(&pkg)
		if errors.Is(err, io.EOF) {
			return packages, nil
		}
		if err != nil {
			return nil, err
		}
		if !partial {
			if err := validatePackageInput(pkg); err != nil {
				return nil, err
			}
		}
		packages = append(packages, pkg)
	}
}

func validatePackageInput(pkg packageInput) error {
	if pkg.Incomplete || pkg.Error != nil || len(pkg.DepsErrors) != 0 || len(pkg.CgoFiles) != 0 {
		return fmt.Errorf("unsupported package graph for %s", pkg.ImportPath)
	}
	return nil
}

// Go emits dependencies before their importers. Follow the selected packages
// backward so excluded packages and their private dependencies never enter
// the index. A selected package that needs excluded inputs fails closed.
func filterWorkspacePackages(order []packageInput, workspace Workspace, observed map[string]watch.Fingerprint) ([]packageInput, error) {
	required := make(map[string]bool)
	selected := make([]packageInput, 0, len(order))
	for _, pkg := range slices.Backward(order) {
		needed := required[pkg.ImportPath]
		if pkg.DepOnly && !needed {
			continue
		}
		excluded := pkg.Dir != "" && (slices.ContainsFunc(workspace.ExcludedRoots, func(root string) bool { return watch.Within(root, pkg.Dir) }) ||
			slices.ContainsFunc(workspace.SourceRoots, func(root string) bool { return watch.Within(root, pkg.Dir) }) && !observed[pkg.Dir].Mode.IsDir())
		if excluded {
			if needed {
				return nil, errors.New("selected package imports an excluded directory")
			}
			continue
		}
		if err := validatePackageInput(pkg); err != nil {
			return nil, err
		}
		delete(required, pkg.ImportPath)
		for _, imported := range pkg.Imports {
			required[effectiveImport(pkg, imported)] = true
		}
		for _, imported := range pkg.ImportMap {
			required[imported] = true
		}
		selected = append(selected, pkg)
	}
	if len(required) != 0 {
		return nil, errors.New("selected package graph is incomplete")
	}
	slices.Reverse(selected)
	return selected, nil
}

type moduleKey struct {
	Path, Version, Dir, GoMod, GoVersion string
	Main                                 bool
	Replace                              *moduleKey
}

type keyBuilder struct {
	ctx                  context.Context
	maxBytes             int64
	inputBytes           int64
	root                 string
	workspaceFile        string
	workspaceDeclaration string
	moduleRoots          []string
	externalModuleRoots  []string
	vendorRoot           string
	sourceRoots          []string
	stats                *Work
	checked              map[string]struct{}
	verifiedSources      map[string][]byte
	workspace            map[string]watch.Fingerprint
	checkoutInput        watch.Snapshot
	external             map[string]watch.Fingerprint
	externalScope        watch.Options
	retry                map[string][]byte
	toolchain            string
	namespace            string
	tags                 []string
}

// workspaceMetadataDigest compares the observed checkout with the prior
// checkout. Whole-line ASCII comments and blank lines after the last go.mod
// directive have no metadata effect. File keys still use their actual bytes.
func (b *keyBuilder) workspaceMetadataDigest() ([sha256.Size]byte, error) {
	var mod string
	var data []byte
	if b.workspaceFile == "" {
		mod = filepath.Join(b.root, "go.mod")
		var err error
		data, err = b.read(mod)
		if err != nil {
			return [sha256.Size]byte{}, err
		}
		b.checked[mod] = struct{}{}
	}
	hash := sha256.New()
	encoder := json.NewEncoder(hash)
	for _, path := range slices.Sorted(maps.Keys(b.workspace)) {
		entry := b.workspace[path]
		if path == mod {
			trimmed := trimModuleTrailer(data)
			entry.Digest = sha256.Sum256(trimmed)
			entry.Size = int64(len(trimmed))
			entry.Modified = time.Time{}
		}
		if err := encoder.Encode(struct {
			Path []byte
			File watch.Fingerprint
		}{[]byte(path), entry}); err != nil {
			return [sha256.Size]byte{}, err
		}
	}
	return [sha256.Size]byte(hash.Sum(nil)), nil
}

func trimModuleTrailer(data []byte) []byte {
	for len(data) != 0 && data[len(data)-1] == '\n' {
		end := len(data) - 1
		begin := bytes.LastIndexByte(data[:end], '\n') + 1
		line := bytes.Trim(data[begin:end], " \t\r")
		if len(line) != 0 && (!bytes.HasPrefix(line, []byte("//")) || slices.ContainsFunc(line, func(b byte) bool {
			return b != '\t' && (b < ' ' || b > '~')
		})) {
			break
		}
		data = data[:begin]
	}
	return data
}

// observes reports whether the checkout inventory covers path; see
// Workspace.observes.
func (b *keyBuilder) observes(path string) bool {
	return Workspace{VendorRoot: b.vendorRoot, SourceRoots: b.sourceRoots}.observes(b.root, path)
}

func (b *keyBuilder) inputScope(path string) map[string]watch.Fingerprint {
	if b.observes(path) ||
		b.workspaceFile != "" && (path == b.workspaceFile || path == b.workspaceDeclaration || path == b.workspaceFile+".sum" ||
			slices.ContainsFunc(b.externalModuleRoots, func(root string) bool { return watch.Within(root, path) })) {
		return b.workspace
	}
	return b.external
}

func (b *keyBuilder) verifyInput(path string, data []byte) error {
	scope := b.inputScope(path)
	if scope == nil {
		return nil
	}
	entry, ok := scope[path]
	if !ok || !entry.Mode.IsRegular() || entry.HeaderBytes != 0 || sha256.Sum256(data) != entry.Digest {
		return ErrInputsChanged
	}
	return nil
}

func (b *keyBuilder) read(path string) ([]byte, error) {
	limit := int64(-1)
	if b.maxBytes > 0 {
		limit = b.maxBytes - b.inputBytes
		if limit <= 0 {
			return nil, ErrInputBudget
		}
	}
	data, err := b.readInput(path, limit)
	b.inputBytes += int64(len(data))
	return data, err
}

func (b *keyBuilder) readInput(path string, limit int64) ([]byte, error) {
	start := time.Now()
	defer b.stats.elapsed("verified-input-read", start)
	if err := b.ctx.Err(); err != nil {
		return nil, err
	}
	if data, found, err := b.checkoutInput.ReadAliasedFile(b.ctx, path, limit); found {
		b.stats.LogicalBytesRead += int64(len(data))
		switch {
		case errors.Is(err, safefs.ErrTooLarge):
			return nil, ErrInputBudget
		case errors.Is(err, safefs.ErrChanged):
			return nil, ErrInputsChanged
		case err == nil:
			err = b.verifyInput(path, data)
		}
		return data, err
	}
	var data []byte
	var err error
	if limit < 0 {
		// #nosec G304 -- The standalone research driver uses a prepared fixture and the selected Go metadata.
		data, err = os.ReadFile(path)
	} else {
		root, openErr := safefs.OpenRoot(filepath.Dir(path))
		if openErr != nil {
			return nil, openErr
		}
		data, _, err = safefs.ReadFile(b.ctx, root, filepath.Base(path), limit)
		if errors.Is(err, safefs.ErrNotRegular) && b.externalScope.LinkRoot != "" {
			// A local dependency can hold a link into the selected checkout.
			data, err = watch.ReadLinkedInput(b.ctx, b.externalScope, path, limit)
		}
		if errors.Is(err, safefs.ErrTooLarge) {
			err = ErrInputBudget
		}
		err = errors.Join(err, root.Close())
	}
	b.stats.LogicalBytesRead += int64(len(data))
	if err == nil {
		err = b.verifyInput(path, data)
	}
	return data, err
}

// fileKey uses a byte digest from the observation that the publication must
// subsequently validate. Unobserved builds still read inputs as they key them.
func (b *keyBuilder) fileKey(path string) (string, source, error) {
	if err := b.ctx.Err(); err != nil {
		return "", source{}, err
	}
	scope := b.inputScope(path)
	if b.workspace == nil || scope == nil {
		data, err := b.read(path)
		if err != nil {
			return "", source{}, err
		}
		return b.stats.digest(data), source{data: data}, nil
	}
	entry, ok := scope[path]
	if !ok || !entry.Mode.IsRegular() || entry.HeaderBytes != 0 {
		return "", source{}, ErrInputsChanged
	}
	if b.maxBytes > 0 {
		remaining := b.maxBytes - b.inputBytes
		if remaining <= 0 || entry.Size > remaining {
			return "", source{}, ErrInputBudget
		}
	}
	b.inputBytes += entry.Size
	b.stats.ObservedKeyBytes += entry.Size
	return hex.EncodeToString(entry.Digest[:]), source{path: path}, nil
}

func (b *keyBuilder) readSources(sources []source) error {
	if err := b.ctx.Err(); err != nil {
		return err
	}
	for i := range sources {
		if sources[i].path == "" {
			continue
		}
		path := sources[i].path
		if data, ok := b.verifiedSources[path]; ok {
			sources[i].data = data
			continue
		}
		data, err := b.readInput(path, b.inputScope(path)[path].Size)
		if errors.Is(err, ErrInputBudget) || errors.Is(err, os.ErrNotExist) {
			return ErrInputsChanged
		}
		if err != nil {
			return err
		}
		sources[i].data = data
	}
	return nil
}

// Declaration bytes must agree with the input observation even when their
// selected package metadata and resulting artifacts are unchanged.
func (b *keyBuilder) verifyDeclaration(path string, optional bool) error {
	if _, ok := b.checked[path]; ok {
		return nil
	}
	_, err := b.read(path)
	if optional && errors.Is(err, os.ErrNotExist) {
		if _, existed := b.inputScope(path)[path]; existed {
			return ErrInputsChanged
		}
		err = nil
	}
	if err != nil {
		return err
	}
	b.checked[path] = struct{}{}
	return nil
}

func (b *keyBuilder) module(m *module) (*moduleKey, error) {
	if m == nil {
		return nil, nil
	}
	var declaration string
	if m.GoMod != "" {
		if err := b.verifyDeclaration(m.GoMod, false); err != nil {
			return nil, err
		}
		declaration = logical(b.root, m.GoMod)
	}
	replacement, err := b.module(m.Replace)
	if err != nil {
		return nil, err
	}
	return &moduleKey{Path: m.Path, Version: m.Version, Dir: logical(b.root, m.Dir), GoMod: declaration,
		GoVersion: m.GoVersion, Main: m.Main, Replace: replacement}, nil
}

func effectiveImport(pkg packageInput, name string) string {
	if mapped, ok := pkg.ImportMap[name]; ok {
		return mapped
	}
	return name
}

func (b *keyBuilder) version(pkg packageInput, dependencies map[string]string) (packageVersion, error) {
	version, err := b.localVersion(pkg)
	if err != nil {
		return packageVersion{}, err
	}
	return b.keyVersion(version, dependencies)
}

// localVersion keys the inputs of pkg that do not depend on its imports. It
// charges the input budget, so a build calls it in the order of the graph,
// and finishes the key with keyVersion once the imports have keys.
func (b *keyBuilder) localVersion(pkg packageInput) (packageVersion, error) {
	start := time.Now()
	defer b.stats.elapsed("verified-input-hashing", start)
	config, err := b.module(pkg.Module)
	if err != nil {
		return packageVersion{}, err
	}
	canonicalPath, err := packagePath(pkg)
	if err != nil {
		return packageVersion{}, err
	}
	var files []inputKey
	var sources []source
	for fileSet, names := range [][]string{pkg.GoFiles, pkg.EmbedFiles, pkg.SFiles, pkg.SysoFiles} {
		for _, name := range names {
			path := filepath.Join(pkg.Dir, name)
			digest, src, err := b.fileKey(path)
			if err != nil {
				return packageVersion{}, err
			}
			logicalName := logical(b.root, path)
			files = append(files, inputKey{logicalName, digest, fileSet == 0})
			if fileSet == 0 {
				src.name = logicalName
				sources = append(sources, src)
			}
		}
	}
	// The artifact depends on the selected Go graph and bytes, including
	// language version and source positions. Declaration text is verified
	// separately and may differ between equivalent builds.
	value := packageKeyInputs{Toolchain: b.toolchain, Namespace: b.namespace, Name: pkg.Name,
		ImportPath: pkg.ImportPath, PackagePath: canonicalPath, ForTest: pkg.ForTest,
		Directory: logical(b.root, pkg.Dir), DependencyOnly: pkg.DepOnly,
		Module: config, Tags: b.tags, Files: files, ImportMap: pkg.ImportMap}
	encoded, err := json.Marshal(value)
	if err != nil {
		return packageVersion{}, err
	}
	return packageVersion{input: pkg, local: b.stats.digest(encoded), sources: sources, identity: value,
		observed: b.observes(pkg.Dir)}, nil
}

// keyVersion completes the key of a version from localVersion with the
// importer keys of its imports.
func (b *keyBuilder) keyVersion(version packageVersion, dependencies map[string]string) (packageVersion, error) {
	start := time.Now()
	defer b.stats.elapsed("verified-input-hashing", start)
	pkg := version.input
	imports := make(map[string]string, len(pkg.Imports)+len(pkg.ImportMap))
	for _, imported := range pkg.Imports {
		imported = effectiveImport(pkg, imported)
		key, ok := dependencies[imported]
		if !ok {
			return packageVersion{}, fmt.Errorf("dependency order is incomplete for %s", imported)
		}
		imports[imported] = key
	}
	for alias, imported := range pkg.ImportMap {
		key, ok := dependencies[imported]
		if !ok {
			return packageVersion{}, fmt.Errorf("unresolved package import %s", imported)
		}
		imports[alias] = key
	}
	deps, err := json.Marshal(imports)
	if err != nil {
		return packageVersion{}, err
	}
	version.key, version.dependencies = b.stats.digest(append([]byte(version.local), deps...)), deps
	return version, nil
}

// importerKey identifies what a downstream checker and its facts can use:
// the package's API, digested from export data without positions when known.
// The owning artifact still uses all source bytes. Limit the cutoff to observed
// packages and preserve configuration, logical file names, non-Go input
// digests, import aliases, and all transitive dependency identities.
func (v packageVersion) importerKey(api [sha256.Size]byte, known bool, stats *Work) (string, error) {
	if !v.observed || !known {
		return v.key, nil
	}
	// The package key has already been encoded. This file list belongs only
	// to this construction and is discarded when the build step returns.
	for i := range v.identity.Files {
		if v.identity.Files[i].GoSource {
			v.identity.Files[i].Digest = ""
		}
	}
	proof := struct {
		Inputs       packageKeyInputs
		Dependencies json.RawMessage
		API          [sha256.Size]byte
	}{v.identity, v.dependencies, api}
	encoded, err := json.Marshal(proof)
	if err != nil {
		return "", err
	}
	return stats.digest(encoded), nil
}

func normalizedTags(tags []string) []string {
	tags = append([]string{}, tags...)
	slices.Sort(tags)
	return slices.Compact(tags)
}
