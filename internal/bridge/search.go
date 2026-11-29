package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
)

const (
	SearchTool          = "goplsd_search"
	SearchOperation     = "workspace_symbols"
	maxSearchContexts   = 16
	maxSearchQueryBytes = 512
)

type SearchParams struct {
	ContextIDs []string `json:"contextIds"`
	Operation  string   `json:"operation"`
	Query      string   `json:"query"`
}

type SearchContext struct {
	Choice
	State        string            `json:"state"`
	Provenance   *SearchProvenance `json:"provenance,omitempty"`
	NativeResult json.RawMessage   `json:"nativeResult,omitempty"`
	Failure      *contract.Failure `json:"failure,omitempty"`
}

// SearchProvenance keeps full native identities in decimal strings so clients
// that decode JSON numbers through IEEE 754 doubles preserve the values.
type SearchProvenance struct {
	BackendEpoch string `json:"backendEpoch"`
	Generation   string `json:"generation"`
	Sequence     string `json:"sequence"`
	Revision     string `json:"revision"`
}

type SearchReport struct {
	Operation string          `json:"operation"`
	Complete  bool            `json:"complete"`
	Contexts  []SearchContext `json:"contexts"`
}

// SearchRouter is optional so single-context routers and transports do not
// acquire a new search requirement.
type SearchRouter interface {
	Search(context.Context, SearchParams, string) (SearchReport, error)
}

var contextIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

func (p SearchParams) Validate() error {
	if p.Operation != SearchOperation {
		return contract.NewError(contract.CodeUnsupportedBackend, contract.Identity{}, nil)
	}
	if len(p.ContextIDs) < 1 || len(p.ContextIDs) > maxSearchContexts ||
		len(p.Query) > maxSearchQueryBytes || strings.TrimSpace(p.Query) == "" {
		return contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
	}
	seen := make(map[string]bool, len(p.ContextIDs))
	for _, id := range p.ContextIDs {
		if !contextIDPattern.MatchString(id) || seen[id] {
			return contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
		}
		seen[id] = true
	}
	return nil
}

func searchTool() *mcp.Tool {
	return &mcp.Tool{
		Name:        SearchTool,
		Description: "Find workspace symbols in explicitly selected saved-file contexts. Returns each branch's results and provenance separately, including partial failures. Supports workspace_symbols only.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"contextIds": map[string]any{
					"type": "array", "minItems": 1, "maxItems": maxSearchContexts, "uniqueItems": true,
					"items": map[string]any{"type": "string", "pattern": contextIDPattern.String()},
				},
				"operation": map[string]any{"type": "string", "enum": []string{SearchOperation}},
				"query":     map[string]any{"type": "string", "minLength": 1, "maxLength": maxSearchQueryBytes},
			},
			"required":             []string{"contextIds", "operation", "query"},
			"additionalProperties": false,
		},
	}
}

func (c *connection) search(ctx context.Context, raw json.RawMessage, minimum uint64) (*mcp.CallToolResult, error) {
	router, ok := c.router.(SearchRouter)
	if !ok || minimum != 0 {
		return nil, contract.NewError(contract.CodeUnsupportedBackend, contract.Identity{}, nil)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var params SearchParams
	if err := decoder.Decode(&params); err != nil {
		return nil, contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, err)
	}
	report, err := router.Search(ctx, params, c.clientID)
	if err != nil {
		return nil, err
	}
	completed := 0
	for _, entry := range report.Contexts {
		if entry.State == "completed" {
			completed++
		}
	}
	return &mcp.CallToolResult{
		Content:           []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf("Workspace symbol search completed in %d of %d selected contexts.", completed, len(report.Contexts))}},
		StructuredContent: report,
	}, nil
}
