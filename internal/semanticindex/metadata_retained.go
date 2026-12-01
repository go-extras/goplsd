package semanticindex

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/go-extras/goplsd/internal/watch"
)

// Bound resident graph data independently of the transient Go output budget.
// Larger graphs continue through ordinary discovery.
const maxRetainedGraph = 2 << 20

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

// reuseMetadata applies only between two exact input observations of the same
// qualified checkout. It permits edits to selected Go bodies whose bounded
// loader prefix remains identical. Full digests still key package artifacts,
// and both checkout and external scopes are verified again before publication.
func reuseMetadata(ctx context.Context, p publishRequest, prior *snapshot, builder *keyBuilder) (discoveredInputs, bool) {
	if !p.goHeaders || p.inputAliases || p.validate == nil || prior == nil || len(prior.metadata) == 0 ||
		p.previous.HasAliases || p.previous.Revision == "" || p.previous.Revision != prior.inputRevision ||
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
		if !watch.Within(builder.root, pkg.Dir) {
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
			header, ok := old.artifact.headers[logical(builder.root, path)]
			if !ok {
				return false
			}
			data, err := builder.readInput(path, builder.workspace[path].Size)
			if err != nil || len(data) < header.Bytes || sha256.Sum256(data[:header.Bytes]) != header.Digest {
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
