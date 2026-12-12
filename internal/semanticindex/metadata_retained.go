package semanticindex

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/go-extras/goplsd/internal/watch"
)

// Bound resident graph data independently of the transient Go output budget.
// Larger graphs continue through ordinary discovery.
const maxRetainedGraph = 2 << 20

// checkoutContentDigest identifies a checkout by selected bytes and names, not
// by its commit or physical path. Modification times and filesystem identities
// deliberately do not participate: the manager has already observed the bytes
// and validates the same inventory again before publishing the session.
// Checkouts with selected inputs outside root use ordinary Go discovery.
func checkoutContentDigest(root string, inputs watch.Snapshot) ([sha256.Size]byte, bool) {
	if root == "" || len(inputs.Entries) == 0 {
		return [sha256.Size]byte{}, false
	}
	hash := sha256.New()
	encoder := json.NewEncoder(hash)
	for _, path := range slices.Sorted(maps.Keys(inputs.Entries)) {
		name, err := filepath.Rel(root, path)
		if err != nil || !filepath.IsLocal(name) {
			return [sha256.Size]byte{}, false
		}
		name = filepath.ToSlash(name)
		// Git metadata proves checkout binding separately. A linked worktree's
		// .git marker contains its unique administration path and is not source
		// content, so including it would prevent sharing identical trees.
		if name == ".git" || strings.HasPrefix(name, ".git/") {
			continue
		}
		entry := inputs.Entries[path]
		// Go embeds a regular file but not a link to one.
		link := inputs.FileLink(path)
		if link != "" {
			if link, err = filepath.Rel(root, link); err != nil || !filepath.IsLocal(link) {
				return [sha256.Size]byte{}, false
			}
		}
		value := struct {
			Path        string
			Digest      [sha256.Size]byte
			Size        int64
			Mode        uint32
			HeaderBytes int
			Link        string
		}{name, entry.Digest, entry.Size, uint32(entry.Mode), entry.HeaderBytes, filepath.ToSlash(link)}
		if err := encoder.Encode(value); err != nil {
			return [sha256.Size]byte{}, false
		}
	}
	return [sha256.Size]byte(hash.Sum(nil)), true
}

func retainMetadata(order []packageInput) ([]byte, error) {
	output := limitedOutput{max: maxRetainedGraph}
	compressed, err := gzip.NewWriterLevel(&output, gzip.BestSpeed)
	if err != nil {
		return nil, err
	}
	encoder := json.NewEncoder(compressed)
	for _, input := range order {
		if err := encoder.Encode(input); err != nil {
			return nil, errors.Join(err, compressed.Close())
		}
	}
	if err := compressed.Close(); err != nil {
		return nil, err
	}
	return output.buffer.Bytes(), nil
}

func decodeRetainedMetadata(data []byte) ([]packageInput, error) {
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	order, decodeErr := decodePackageOrder(reader)
	return order, errors.Join(decodeErr, reader.Close())
}

// reuseSiblingMetadata rebases an exact content match onto another linked
// worktree. The profile shard and tags are already identical. Dependencies and
// the SDK are observed again at attachment; only the path-dependent Go package
// graph and its immutable artifacts are reused.
func reuseSiblingMetadata(ctx context.Context, p publishRequest, prior *snapshot, builder *keyBuilder) (discoveredInputs, bool, error) {
	if p.validate != nil || prior == nil || prior.root == p.Root || !p.goHeaders || !prior.goHeaders ||
		len(prior.metadata) == 0 || !slices.Equal(p.Tags, prior.tags) ||
		!reflect.DeepEqual(prior.selection.rebase(prior.root, p.Root), p.selection.rebase(p.Root, p.Root)) {
		return discoveredInputs{}, false, nil
	}
	started := time.Now()
	defer builder.stats.elapsed("sibling-graph-reuse", started)
	var inputs watch.Snapshot
	if prior.external != nil {
		proofStarted := time.Now()
		observed, err := prior.external.observations.Observe(ctx)
		builder.stats.elapsed("sibling-external-proof", proofStarted)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return discoveredInputs{}, false, ctxErr
			}
			return discoveredInputs{}, false, nil
		}
		if observed.Revision != prior.external.revision {
			return discoveredInputs{}, false, nil
		}
		inputs = observed
	}
	rebaseStarted := time.Now()
	order, err := decodeRetainedMetadata(prior.metadata)
	if err != nil {
		return discoveredInputs{}, false, nil
	}
	order, ok := rebasePackageOrder(order, prior.root, p.Root)
	if !ok || len(order) == 0 {
		return discoveredInputs{}, false, nil
	}
	graph, err := graphDigest(order)
	if err != nil {
		return discoveredInputs{}, false, err
	}
	metadata, err := retainMetadata(order)
	if err != nil {
		return discoveredInputs{}, false, nil
	}
	workspace, err := builder.workspaceMetadataDigest()
	if err != nil {
		return discoveredInputs{}, false, err
	}
	builder.stats.elapsed("sibling-graph-rebase", rebaseStarted)
	return discoveredInputs{order: order, inputs: inputs, external: prior.external, graph: graph,
		workspace: workspace, metadata: metadata}, true, nil
}

// rebase returns the selection that w makes in fromRoot for the checkout at
// toRoot. Profiles that select other directories or another go.work file can
// share an index, and equal content does not make their graphs equal.
func (w Workspace) rebase(fromRoot, toRoot string) Workspace {
	move := func(path string) string {
		if path == "" {
			return ""
		}
		return rebasePath(fromRoot, toRoot, path)
	}
	moveAll := func(paths []string) []string {
		moved := make([]string, len(paths))
		for i, path := range paths {
			moved[i] = move(path)
		}
		return moved
	}
	return Workspace{File: move(w.File), Declaration: move(w.Declaration), ModuleRoots: moveAll(w.ModuleRoots),
		ModulePaths: moveAll(w.ModulePaths), VendorRoot: move(w.VendorRoot), SourceRoots: moveAll(w.SourceRoots),
		ExcludedRoots: moveAll(w.ExcludedRoots), FilterDirectories: w.FilterDirectories}
}

func rebasePackageOrder(order []packageInput, fromRoot, toRoot string) ([]packageInput, bool) {
	for i := range order {
		inside := watch.Within(fromRoot, order[i].Dir)
		if !order[i].DepOnly && !inside {
			return nil, false
		}
		if inside {
			order[i].Dir = rebasePath(fromRoot, toRoot, order[i].Dir)
		}
		var ok bool
		order[i].Module, ok = rebaseModule(order[i].Module, fromRoot, toRoot)
		if !ok {
			return nil, false
		}
	}
	return order, true
}

func rebaseModule(value *module, fromRoot, toRoot string) (*module, bool) {
	if value == nil {
		return nil, true
	}
	result := *value
	if result.Main && result.Dir != "" && !watch.Within(fromRoot, result.Dir) {
		return nil, false
	}
	// An unversioned module outside the checkout is a local replacement. Its
	// content is not represented by this root-relative identity.
	if !result.Main && result.Version == "" && result.Dir != "" && !watch.Within(fromRoot, result.Dir) {
		return nil, false
	}
	if watch.Within(fromRoot, result.Dir) {
		result.Dir = rebasePath(fromRoot, toRoot, result.Dir)
	}
	if watch.Within(fromRoot, result.GoMod) {
		result.GoMod = rebasePath(fromRoot, toRoot, result.GoMod)
	}
	var ok bool
	result.Replace, ok = rebaseModule(result.Replace, fromRoot, toRoot)
	if !ok {
		return nil, false
	}
	return &result, true
}

func rebasePath(fromRoot, toRoot, path string) string {
	relative, err := filepath.Rel(fromRoot, path)
	if err != nil || !filepath.IsLocal(relative) {
		return path
	}
	return filepath.Join(toRoot, relative)
}

// reuseMetadata applies only between two exact input observations of the same
// qualified checkout. It permits edits to selected Go files whose loader
// header keeps its meaning. Full digests still key package artifacts,
// and both checkout and external scopes are verified again before publication.
func reuseMetadata(ctx context.Context, p publishRequest, prior *snapshot, builder *keyBuilder) (discoveredInputs, bool) {
	if !p.goHeaders || p.inputAliases || p.validate == nil || prior == nil || len(prior.metadata) == 0 ||
		p.previous.GoAliases || !p.previous.SameFileLinks(p.checkoutInput) || p.previous.Revision == "" || p.previous.Revision != prior.inputRevision ||
		!slices.Equal(p.Tags, prior.tags) {
		return discoveredInputs{}, false
	}
	observed := p.observed.matches(prior)
	speculative := p.observed.speculative && prior.external != nil && len(prior.external.inputs) != 0
	if !observed && !speculative {
		return discoveredInputs{}, false
	}
	start := time.Now()
	defer builder.stats.elapsed("retained-metadata-proof", start)
	changed, ok := changedGoSources(p.previous.Entries, p.inputs)
	if !ok || len(changed) == 0 {
		return discoveredInputs{}, false
	}
	reader, err := gzip.NewReader(bytes.NewReader(prior.metadata))
	if err != nil {
		return discoveredInputs{}, false
	}
	order, decodeErr := decodePackageOrder(reader)
	closeErr := reader.Close()
	if decodeErr != nil || closeErr != nil || len(order) == 0 || !verifyChangedGoHeaders(order, prior, changed, builder) {
		return discoveredInputs{}, false
	}
	inputs := p.observed.inputs
	var borrowed bool
	if speculative {
		if observed := prior.external.observedInputs.Load(); observed != nil {
			inputs, borrowed = *observed, true
		} else {
			inputs, err = restoreExternalInputs(prior.external.inputs, prior.external)
			if err != nil {
				return discoveredInputs{}, false
			}
		}
	}
	discovery := discoveredInputs{
		order: order, inputs: inputs, external: prior.external,
		graph: prior.graph, metadata: prior.metadata,
	}
	discovery.workspace, err = builder.workspaceMetadataDigest()
	if err == nil && speculative {
		builder.stats.SpeculativeReuses++
		if borrowed {
			builder.stats.ExternalInputBorrows++
		}
	}
	return discovery, err == nil
}

func changedGoSources(previous, observed map[string]watch.Fingerprint) (map[string]struct{}, bool) {
	if len(previous) != len(observed) {
		return nil, false
	}
	changed := make(map[string]struct{})
	for path, old := range previous {
		current, present := observed[path]
		if !present {
			return nil, false
		}
		if old == current {
			continue
		}
		if !old.Mode.IsRegular() || old.Mode != current.Mode || !strings.HasSuffix(path, ".go") ||
			old.HeaderBytes != 0 || current.HeaderBytes != 0 {
			return nil, false
		}
		changed[path] = struct{}{}
	}
	return changed, true
}

func verifyChangedGoHeaders(order []packageInput, prior *snapshot, changed map[string]struct{}, builder *keyBuilder) bool {
	verified := make(map[string][]byte, len(changed))
	for _, pkg := range order {
		if !builder.observes(pkg.Dir) {
			continue
		}
		for _, name := range pkg.GoFiles {
			path := filepath.Join(pkg.Dir, name)
			if _, changed := changed[path]; !changed {
				continue
			}
			old, replaced := prior.delta[pkg.ImportPath]
			if !replaced {
				old = prior.base[pkg.ImportPath]
			}
			if old.artifact == nil {
				return false
			}
			previous, ok := old.artifact.headers[logical(builder.root, path)]
			if !ok {
				return false
			}
			data, err := builder.readInput(path, builder.workspace[path].Size)
			if err != nil {
				return false
			}
			if header, ok := watch.ProveGoHeader(data); !ok || header != previous {
				return false
			}
			verified[path] = data
		}
	}
	if len(verified) != len(changed) {
		return false
	}
	builder.verifiedSources = verified
	return true
}
