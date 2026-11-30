package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/semanticindex"
	"github.com/go-extras/goplsd/internal/watch"
)

const (
	indexDefinition = "goplsd_index_definition"
	indexReferences = "goplsd_index_references"
)

type indexedClient struct {
	session  *indexedSession
	snapshot *indexedSnapshot
	closed   atomic.Bool
}

func (c *indexedClient) Close() error {
	c.closed.Store(true)
	return nil
}

func (c *indexedClient) available(ctx context.Context) error {
	if c.closed.Load() || c.snapshot != c.session.snapshot.Load() {
		return contract.NewError(contract.CodeStaleGeneration, c.snapshot.identity, nil)
	}
	return c.session.available(ctx)
}

func (c *indexedClient) InitializeResult() *mcp.InitializeResult {
	return &mcp.InitializeResult{Instructions: "The saved-file index provides scoped definitions and references. Use a separate native MCP connection for other Go operations."}
}

func indexedTool(name, description string, references bool) *mcp.Tool {
	properties := map[string]any{
		"uri":        map[string]any{"type": "string", "description": "Absolute file URI in the selected checkout."},
		"byteOffset": map[string]any{"type": "integer", "minimum": 0, "description": "Zero-based UTF-8 byte offset in the saved file."},
	}
	if references {
		properties["includeDeclaration"] = map[string]any{"type": "boolean", "default": true}
	}
	return &mcp.Tool{Name: name, Description: description, InputSchema: map[string]any{
		"type": "object", "properties": properties, "required": []string{"uri", "byteOffset"}, "additionalProperties": false,
	}}
}

func (c *indexedClient) ListTools(ctx context.Context, params *mcp.ListToolsParams) (*mcp.ListToolsResult, error) {
	if err := c.available(ctx); err != nil {
		return nil, err
	}
	if params != nil && params.Cursor != "" {
		return nil, contract.NewError(contract.CodeInvalidConfiguration, c.snapshot.identity, nil)
	}
	return &mcp.ListToolsResult{Tools: []*mcp.Tool{
		indexedTool(indexDefinition, "Find an indexed definition using saved Go sources.", false),
		indexedTool(indexReferences, "Find exact references in the indexed saved Go sources.", true),
	}}, nil
}

type indexArguments struct {
	URI                string `json:"uri"`
	ByteOffset         *int   `json:"byteOffset"`
	IncludeDeclaration *bool  `json:"includeDeclaration,omitempty"`
}

type indexPoint struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

type indexRange struct {
	Start indexPoint `json:"start"`
	End   indexPoint `json:"end"`
}

type indexLocation struct {
	URI   string     `json:"uri"`
	Range indexRange `json:"range"`
}

type indexResult struct {
	Engine    string          `json:"engine"`
	Coverage  string          `json:"coverage"`
	Locations []indexLocation `json:"locations"`
}

func (c *indexedClient) CallTool(ctx context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	if err := c.available(ctx); err != nil {
		return nil, err
	}
	s := c.session
	return s.lookupIndexedTool(ctx, c.snapshot.identity, params, func(ctx context.Context, query semanticindex.Query, references bool) (semanticindex.Result, error) {
		query.Checkout, query.Generation = s.checkout, c.snapshot.generation
		return s.group.engine.Lookup(ctx, query, references)
	})
}

func (s *indexedSession) lookupIndexedTool(ctx context.Context, identity contract.Identity, params *mcp.CallToolParams, lookup semanticindex.SnapshotLookup) (*mcp.CallToolResult, error) {
	references := params.Name == indexReferences
	if !references && params.Name != indexDefinition {
		return nil, contract.NewError(contract.CodeIndexQuery, identity, nil)
	}
	payload, err := json.Marshal(params.Arguments)
	if err != nil {
		return nil, contract.NewError(contract.CodeInvalidConfiguration, identity, err)
	}
	var args indexArguments
	parser := json.NewDecoder(bytes.NewReader(payload))
	parser.DisallowUnknownFields()
	if err := parser.Decode(&args); err != nil || !errors.Is(parser.Decode(new(any)), io.EOF) ||
		args.ByteOffset == nil || *args.ByteOffset < 0 || (!references && args.IncludeDeclaration != nil) {
		return nil, contract.NewError(contract.CodeInvalidConfiguration, identity, err)
	}
	path, err := watch.URIPath(args.URI)
	if err != nil {
		return nil, contract.NewError(contract.CodeInvalidConfiguration, identity, err)
	}
	path, err = project.CanonicalPath(path)
	if err != nil || !watch.Within(s.root, path) {
		return nil, contract.NewError(contract.CodePermissionDenied, identity, err)
	}
	relative, err := filepath.Rel(s.root, path)
	if err != nil || relative == "." || !filepath.IsLocal(relative) {
		return nil, contract.NewError(contract.CodePermissionDenied, identity, err)
	}
	result, err := lookup(ctx, semanticindex.Query{File: filepath.ToSlash(relative), Offset: *args.ByteOffset,
		IncludeDeclaration: args.IncludeDeclaration == nil || *args.IncludeDeclaration}, references)
	switch {
	case errors.Is(err, semanticindex.ErrUnsupported):
		return nil, contract.NewError(contract.CodeIndexQuery, identity, err)
	case errors.Is(err, semanticindex.ErrStaleGeneration):
		return nil, contract.NewError(contract.CodeStaleGeneration, identity, err)
	case err != nil:
		return nil, err
	}
	locations := make([]indexLocation, 0, len(result.Locations))
	for _, span := range result.Locations {
		logical := filepath.FromSlash(span.File)
		if !filepath.IsLocal(logical) || strings.HasPrefix(logical, "external:") {
			return nil, contract.NewError(contract.CodeIndexQuery, identity, nil)
		}
		locations = append(locations, indexLocation{URI: watch.PathURI(filepath.Join(s.root, logical)),
			Range: indexRange{Start: indexPoint{Line: span.StartLine, Character: span.StartColumn},
				End: indexPoint{Line: span.EndLine, Character: span.EndColumn}}})
	}
	return &mcp.CallToolResult{Content: []mcp.Content{}, StructuredContent: indexResult{
		Engine: "shared-index", Coverage: "complete", Locations: locations,
	}}, nil
}
