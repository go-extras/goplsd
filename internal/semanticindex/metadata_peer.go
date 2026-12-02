package semanticindex

import (
	"context"
	"crypto/sha256"
	"path/filepath"
	"slices"
	"time"

	"github.com/go-extras/goplsd/internal/watch"
)

type moduleChecksums struct {
	mod [sha256.Size]byte
	sum [sha256.Size]byte
}

func checkoutModuleChecksums(root string, inputs map[string]watch.Fingerprint) moduleChecksums {
	return moduleChecksums{
		mod: inputs[filepath.Join(root, "go.mod")].Digest,
		sum: inputs[filepath.Join(root, "go.sum")].Digest,
	}
}

// pickMetadataPeer is a bounded guess under the engine lock. Only the exact
// loaded graph and previously observed external inputs can confirm it.
func (e *Engine) pickMetadataPeer(p publishRequest, declarations moduleChecksums) *snapshot {
	if !e.reuse || !p.goHeaders || p.inputAliases || declarations.mod == ([sha256.Size]byte{}) {
		return nil
	}
	var peer *snapshot
	for _, live := range e.checkouts {
		current := live.versions[live.current]
		if current == nil || current.root == p.Root || current.external == nil || !current.goHeaders ||
			current.moduleChecksums != declarations || current.projectedGraph == ([sha256.Size]byte{}) ||
			!slices.Equal(current.tags, p.Tags) {
			continue
		}
		if peer == nil || peer.number < current.number {
			peer = current
		}
	}
	return peer
}

type metadataPeerObservation struct {
	peer   *snapshot
	inputs watch.Snapshot
}

func observeMetadataPeer(ctx context.Context, peer *snapshot, stats *Work) (metadataPeerObservation, error) {
	if peer == nil {
		return metadataPeerObservation{}, nil
	}
	started := time.Now()
	inputs, err := peer.external.observations.Observe(ctx)
	stats.elapsed("peer-external-scan", started)
	if ctx.Err() != nil {
		return metadataPeerObservation{}, ctx.Err()
	}
	if err != nil || inputs.HasAliases || inputs.Revision != peer.external.revision {
		return metadataPeerObservation{}, nil
	}
	return metadataPeerObservation{peer, inputs}, nil
}

func (o metadataPeerObservation) matches(graph [sha256.Size]byte, modules moduleInputScope) bool {
	return o.peer != nil && graph == o.peer.projectedGraph &&
		slices.Equal(modules.directories, o.peer.external.options.GoCandidates) &&
		slices.Equal(modules.files, o.peer.external.moduleFiles)
}

// projectedGraphDigest compares authoritative loader outputs from different
// checkouts. Only absolute location fields inside the respective roots are
// projected. Every external path and every other loader field remains exact.
func projectedGraphDigest(root string, order []packageInput) ([sha256.Size]byte, error) {
	projected := make([]packageInput, 0, len(order))
	for _, input := range order {
		input.Dir = metadataPath(root, input.Dir)
		input.Module = projectModule(root, input.Module)
		projected = append(projected, input)
	}
	return graphDigest(projected)
}

func projectModule(root string, input *module) *module {
	if input == nil {
		return nil
	}
	projected := *input
	projected.Dir = metadataPath(root, projected.Dir)
	projected.GoMod = metadataPath(root, projected.GoMod)
	projected.Replace = projectModule(root, projected.Replace)
	return &projected
}

func metadataPath(root, path string) string {
	if path == "" {
		return ""
	}
	relative, err := filepath.Rel(root, path)
	if err == nil && filepath.IsLocal(relative) {
		return "checkout:" + filepath.ToSlash(relative)
	}
	return "external:" + path
}
