package semanticindex

import "slices"

const maxRecentArtifacts = 4096

// recentArtifacts keeps immutable packages that just left the live snapshots
// of an engine without a store. Switching back can reuse a checked package
// and its importers by their full keys. No checkout or generation is kept.
// Builds read under buildSlot. Only publication and pruning change the cache,
// with both buildSlot and the engine mutex held.
type recentArtifacts struct {
	byKey map[string]*artifact
	order []string // oldest drop first
}

// forgetLive removes entries only after a successful publication. A rejected
// successor must not consume the entries it used while building.
func (r *recentArtifacts) forgetLive(live map[string]*artifact) {
	r.order = slices.DeleteFunc(r.order, func(key string) bool {
		if live[key] == nil {
			return false
		}
		delete(r.byKey, key)
		return true
	})
}

// keepDropped holds at most one live set of additional entries per engine,
// capped even for large workspaces. Compiler exports and pending stubs do
// not represent type checks and are cheap to recreate.
func (r *recentArtifacts) keepDropped(previous, live map[string]*artifact) {
	limit := min(len(live), maxRecentArtifacts)
	if limit == 0 {
		*r = recentArtifacts{}
		return
	}
	// Entries dropped in one prune have equal age. Stop as soon as the
	// new batch alone fills the cache, even when dropping a large checkout.
	added := 0
	for key, pkg := range previous {
		if live[key] != nil || pkg.compilerExport != "" || pkg.exportPending {
			continue
		}
		if r.byKey == nil {
			r.byKey = make(map[string]*artifact)
		}
		r.byKey[key] = pkg
		r.order = append(r.order, key)
		added++
		if added == limit {
			break
		}
	}
	if excess := len(r.order) - limit; excess > 0 {
		for _, key := range r.order[:excess] {
			delete(r.byKey, key)
		}
		r.order = slices.Delete(r.order, 0, excess)
	}
}
