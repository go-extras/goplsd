package manager

import (
	"crypto/sha256"
	"encoding/json"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/editguard"
	"github.com/go-extras/goplsd/internal/watch"
)

// savedPreview binds one successful, non-applying calculation to the exact
// arguments, input files, edit targets and response observed before a save.
// Only a fresh calculation with all of these unchanged can be delivered.
type savedPreview struct {
	proposal  *editguard.Proposal
	before    watch.Snapshot
	arguments [sha256.Size]byte
	response  [sha256.Size]byte
	files     []string
}

func capturePreview(name string, arguments json.RawMessage, before watch.Snapshot, proposal *editguard.Proposal, result *mcp.CallToolResult) *savedPreview {
	if proposal == nil || result == nil || result.IsError {
		return nil
	}
	var selectors struct {
		File  string
		Files []string
	}
	if json.Unmarshal(arguments, &selectors) != nil {
		return nil
	}
	var files []string
	switch name {
	case "go_rename_symbol":
		if selectors.File == "" || len(proposal.Preconditions) == 0 {
			return nil
		}
		files = []string{selectors.File}
	case "go_diagnostics":
		if len(selectors.Files) == 0 {
			return nil
		}
		files = selectors.Files
	default:
		return nil
	}
	for _, target := range proposal.Preconditions {
		path, err := watch.URIPath(target.URI)
		if err != nil || !target.Exists || target.Version != nil || target.SHA256 == "" {
			return nil
		}
		files = append(files, path)
	}
	body, err := json.Marshal(result)
	if err != nil {
		return nil
	}
	return &savedPreview{
		proposal: proposal, before: before, files: files,
		arguments: sha256.Sum256(arguments), response: sha256.Sum256(body),
	}
}

func (p *savedPreview) compatible(policy editguard.Policy, arguments json.RawMessage, configuration []string) bool {
	previous := p.proposal
	next := policy.Identity
	if next.ContextID != previous.Identity.ContextID || next.BackendEpoch != previous.Identity.BackendEpoch ||
		next.Generation <= previous.Identity.Generation || policy.ProfileKey != previous.ProfileKey ||
		policy.OriginClient != previous.OriginClient || policy.DiskRevision == previous.DiskRevision ||
		sha256.Sum256(arguments) != p.arguments || !configurationMatches(configuration, p.before, policy.Snapshot) {
		return false
	}
	// Accept only direct, fully hashed files present in both inventories.
	// Header-only witnesses and logical aliases cannot establish that proof.
	for _, file := range p.files {
		prior, known := p.before.Entries[file]
		current, found := policy.Snapshot.Entries[file]
		if !known || !found || !prior.Mode.IsRegular() || prior.HeaderBytes != 0 || p.before.FileLink(file) != "" ||
			policy.Snapshot.FileLink(file) != "" || current != prior {
			return false
		}
	}
	return true
}

func (p *savedPreview) identical(proposal *editguard.Proposal, result *mcp.CallToolResult) bool {
	if proposal == nil || result == nil || result.IsError || !slices.Equal(proposal.Preconditions, p.proposal.Preconditions) {
		return false
	}
	body, err := json.Marshal(result)
	return err == nil && sha256.Sum256(body) == p.response
}
