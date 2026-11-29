package backend

import "github.com/go-extras/goplsd/internal/contract"

// Release describes one audited stock backend and its attached MCP wire identity.
// MCPServerVersion is the upstream implementation's wire version, not the gopls
// release version. An upgrade must qualify a new row and its protocol fixtures.
type Release struct {
	Version            string `json:"version"`
	ModuleSum          string `json:"moduleSum"`
	SourceRevision     string `json:"sourceRevision"`
	MCPProtocolVersion string `json:"mcpProtocolVersion"`
	MCPServerName      string `json:"mcpServerName"`
	MCPServerVersion   string `json:"mcpServerVersion"`
}

// SupportedReleases returns an independent copy of the executable compatibility
// matrix. Versions absent from this matrix, including development builds and
// prereleases, are rejected rather than assigned a guessed protocol adapter.
func SupportedReleases() []Release {
	return []Release{{
		Version:            "v0.24.0",
		ModuleSum:          "h1:nPO/LffYa4sP62Ueuema5PPnZPGaZjGl+vZGvbTek4g=",
		SourceRevision:     "1f9922d1dcc5836d5c5bcb552c8fed230f885372",
		MCPProtocolVersion: "2025-11-25",
		MCPServerName:      "gopls",
		MCPServerVersion:   "v1.0.0",
	}}
}

// LookupRelease selects an exact supported release. It never falls back to the
// nearest version or exposes an untrusted version string through a public error.
func LookupRelease(version string) (Release, error) {
	for _, release := range SupportedReleases() {
		if version == release.Version {
			return release, nil
		}
	}
	return Release{}, contract.NewError(contract.CodeUnsupportedBackend, contract.Identity{}, nil)
}
