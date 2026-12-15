package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/keeper"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/safefs"
	"github.com/go-extras/goplsd/internal/semanticindex"
	"github.com/go-extras/goplsd/internal/watch"
)

const (
	indexDefinition      = "goplsd_index_definition"
	indexReferences      = "goplsd_index_references"
	indexBatch           = "goplsd_index_batch"
	maxIndexBatchQueries = 16
	indexedInstructions  = "The saved-file index provides scoped definitions and references. Structured results declare the selected target, build tags, and whether Go test variants are included. When a task needs more than one query, send batches of at most 16 queries in goplsd_index_batch calls so each checkout is verified as few times as possible. Use an individual tool only for a single query, and use a separate native MCP connection for other Go operations."
	indexedBatchHelp     = "Send multiple definition and references queries together; the service verifies one saved-file snapshot for the whole batch."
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
	return &mcp.InitializeResult{Instructions: indexedInstructions}
}

func indexedQuerySchema(operation string, references, directives bool) map[string]any {
	properties := map[string]any{
		"uri":        map[string]any{"type": "string", "description": "Absolute file URI in the selected checkout."},
		"byteOffset": map[string]any{"type": "integer", "minimum": 0, "description": "Zero-based UTF-8 byte offset in the saved file."},
	}
	if references {
		properties["includeDeclaration"] = map[string]any{"type": "boolean", "default": true}
	}
	if directives {
		properties["lineDirectives"] = map[string]any{"type": "boolean", "default": false,
			"description": "Also report where a //line or /*line*/ directive places each location. Locations stay physical; a target is named only if it is a regular file in the selected checkout or source directories."}
	}
	required := []string{"uri", "byteOffset"}
	if operation != "" {
		properties["operation"] = map[string]any{"type": "string", "const": operation}
		required = append(required, "operation")
	}
	return map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}
}

func indexedBatchTool() *mcp.Tool {
	return &mcp.Tool{Name: indexBatch, Description: indexedBatchHelp,
		InputSchema: map[string]any{"type": "object", "required": []string{"queries"}, "additionalProperties": false,
			"properties": map[string]any{
				"queries": map[string]any{
					"type": "array", "minItems": 1, "maxItems": maxIndexBatchQueries,
					"items": map[string]any{"oneOf": []any{indexedQuerySchema("definition", false, true), indexedQuerySchema("references", true, true)}},
				},
				"snapshot": map[string]any{"type": "string", "minLength": 1, "maxLength": 128,
					"description": "Read the published version identified in an indexed result. Omit to verify the latest inputs."},
			},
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
		{Name: indexDefinition, Description: "Find one indexed definition using saved Go sources. Use goplsd_index_batch when the task needs more than one query.", InputSchema: indexedQuerySchema("", false, true)},
		{Name: indexReferences, Description: "Find exact references for one query in the indexed saved Go sources. Use goplsd_index_batch when the task needs more than one query.", InputSchema: indexedQuerySchema("", true, true)},
		indexedBatchTool(),
	}}, nil
}

type indexArguments struct {
	URI                string `json:"uri"`
	ByteOffset         *int   `json:"byteOffset"`
	IncludeDeclaration *bool  `json:"includeDeclaration,omitempty"`
	LineDirectives     bool   `json:"lineDirectives,omitempty"`
}

type indexBatchQuery struct {
	Operation string `json:"operation"`
	indexArguments
}

type indexBatchResult struct {
	Engine   string            `json:"engine"`
	Coverage string            `json:"coverage"`
	Scope    indexScope        `json:"scope"`
	Results  []json.RawMessage `json:"results"`
}

type indexScope struct {
	SavedFiles  bool     `json:"savedFiles"`
	MainModules int      `json:"mainModules"`
	Tests       bool     `json:"tests"`
	GOOS        string   `json:"goos"`
	GOARCH      string   `json:"goarch"`
	CGOEnabled  bool     `json:"cgoEnabled"`
	BuildTags   []string `json:"buildTags"`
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
	URI           string              `json:"uri"`
	Range         indexRange          `json:"range"`
	LineDirective *indexLineDirective `json:"lineDirective,omitempty"`
}

type indexResult struct {
	Engine    string          `json:"engine"`
	Coverage  string          `json:"coverage"`
	Scope     indexScope      `json:"scope"`
	Locations []indexLocation `json:"locations"`
}

func (s *indexedSession) indexScope() indexScope {
	return indexScope{SavedFiles: true, MainModules: s.mainModules, Tests: s.tests,
		GOOS: s.goos, GOARCH: s.goarch, BuildTags: slices.Clone(s.tags)}
}

func (c *indexedClient) CallTool(ctx context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	if err := c.available(ctx); err != nil {
		return nil, err
	}
	s := c.session
	return s.lookupIndexedTool(ctx, c.snapshot.identity, c.snapshot.directives, params, func(ctx context.Context, query semanticindex.Query, references bool) (semanticindex.Result, error) {
		query.Checkout, query.Generation = s.checkout, c.snapshot.generation
		return s.group.engine.Lookup(ctx, query, references)
	})
}

func (c *indexedClient) NeedsExactInputs(params *mcp.CallToolParams) bool {
	// //line targets can be frontend files with no Go or embed dependency.
	payload, err := json.Marshal(params.Arguments)
	if err != nil {
		return true
	}
	if params.Name == indexBatch {
		var args indexBatchArguments
		return decodeIndexArguments(payload, &args) != nil || slices.ContainsFunc(args.Queries, func(query indexBatchQuery) bool {
			return query.LineDirectives
		})
	}
	var args indexArguments
	return decodeIndexArguments(payload, &args) != nil || args.LineDirectives
}

func (s *indexedSession) lookupIndexedTool(ctx context.Context, identity contract.Identity, inputs *lineDirectiveInputs, params *mcp.CallToolParams, lookup semanticindex.SnapshotLookup) (*mcp.CallToolResult, error) {
	if params.Name != indexDefinition && params.Name != indexReferences && params.Name != indexBatch {
		return nil, contract.NewError(contract.CodeIndexQuery, identity, nil)
	}
	payload, err := json.Marshal(params.Arguments)
	if err != nil {
		return nil, contract.NewError(contract.CodeInvalidConfiguration, identity, err)
	}
	if params.Name == indexBatch {
		return s.lookupIndexedBatch(ctx, identity, inputs, payload, lookup)
	}
	var args indexArguments
	if err := decodeIndexArguments(payload, &args); err != nil {
		return nil, contract.NewError(contract.CodeInvalidConfiguration, identity, err)
	}
	var directives *lineDirectiveMapper
	if args.LineDirectives {
		directives = newLineDirectiveMapper(ctx, inputs)
	}
	locations, err := s.indexedLocations(ctx, identity, inputs, args, params.Name == indexReferences, false, lookup, directives)
	if err != nil {
		return nil, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{}, StructuredContent: indexResult{
		Engine: "shared-index", Coverage: "complete", Scope: s.indexScope(), Locations: locations,
	}}, nil
}

func decodeIndexArguments(payload []byte, target any) error {
	parser := json.NewDecoder(bytes.NewReader(payload))
	parser.DisallowUnknownFields()
	return parser.Decode(target)
}

// The routing layer must distinguish a missing token from an invalid one. A
// malformed version selection must never run as a latest disk query.
func indexedSnapshotArgument(arguments any) (string, error) {
	payload, err := json.Marshal(arguments)
	if err != nil {
		return "", failure(contract.CodeInvalidConfiguration, err)
	}
	var args struct {
		Snapshot json.RawMessage `json:"snapshot"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return "", failure(contract.CodeInvalidConfiguration, err)
	}
	if args.Snapshot == nil {
		return "", nil
	}
	var token string
	if err := json.Unmarshal(args.Snapshot, &token); err != nil || token == "" || len(token) > 128 {
		return "", failure(contract.CodeInvalidConfiguration, err)
	}
	return token, nil
}

type indexBatchArguments struct {
	Queries  []indexBatchQuery `json:"queries"`
	Snapshot string            `json:"snapshot,omitempty"`
}

func (s *indexedSession) lookupIndexedBatch(ctx context.Context, identity contract.Identity, inputs *lineDirectiveInputs, payload []byte, lookup semanticindex.SnapshotLookup) (*mcp.CallToolResult, error) {
	var args indexBatchArguments
	if err := decodeIndexArguments(payload, &args); err != nil || len(args.Queries) == 0 || len(args.Queries) > maxIndexBatchQueries {
		return nil, contract.NewError(contract.CodeInvalidConfiguration, identity, err)
	}
	results := make([]json.RawMessage, 0, len(args.Queries))
	// Bound retained answers as they are prepared. The manager applies the
	// existing exact result-size check to the complete envelope.
	remaining := s.pool.maxResultBytes
	// One mapper bounds directive reads across the whole batch.
	var directives *lineDirectiveMapper
	for _, query := range args.Queries {
		references := query.Operation == "references"
		if !references && query.Operation != "definition" {
			return nil, contract.NewError(contract.CodeInvalidConfiguration, identity, nil)
		}
		if query.LineDirectives && directives == nil {
			directives = newLineDirectiveMapper(ctx, inputs)
		}
		locations, err := s.indexedLocations(ctx, identity, inputs, query.indexArguments, references, args.Snapshot != "", lookup, directives)
		if err != nil {
			return nil, err
		}
		encoded, err := json.Marshal(struct {
			Locations []indexLocation `json:"locations"`
		}{locations})
		if err != nil {
			return nil, err
		}
		if len(encoded) > remaining {
			return nil, contract.NewError(contract.CodeResourceExhausted, identity, nil)
		}
		remaining -= len(encoded)
		results = append(results, encoded)
	}
	return &mcp.CallToolResult{Content: []mcp.Content{}, StructuredContent: indexBatchResult{
		Engine: "shared-index", Coverage: "complete", Scope: s.indexScope(), Results: results,
	}}, nil
}

func (s *indexedSession) indexedLocations(ctx context.Context, identity contract.Identity, inputs *lineDirectiveInputs, args indexArguments, references, snapshot bool, lookup semanticindex.SnapshotLookup, directives *lineDirectiveMapper) ([]indexLocation, error) {
	if args.ByteOffset == nil || *args.ByteOffset < 0 || (!references && args.IncludeDeclaration != nil) {
		return nil, contract.NewError(contract.CodeInvalidConfiguration, identity, nil)
	}
	// Directive targets are read from disk at query time. A published
	// snapshot may no longer match the files on disk, so it cannot map them.
	if args.LineDirectives && snapshot {
		return nil, contract.NewError(contract.CodeInvalidConfiguration, identity, errors.New("line directives require a latest-input query"))
	}
	path, err := watch.URIPath(args.URI)
	if err != nil {
		return nil, contract.NewError(contract.CodeInvalidConfiguration, identity, err)
	}
	if !snapshot {
		var inventory watch.Snapshot
		if inputs != nil {
			inventory = inputs.inventory
		}
		path, err = inventory.SourceName(path, project.CanonicalPath)
		if err != nil {
			return nil, contract.NewError(contract.CodePermissionDenied, identity, err)
		}
	}
	relative, err := filepath.Rel(s.root, path)
	name := filepath.ToSlash(relative)
	if err != nil || !filepath.IsLocal(relative) {
		if !s.selection.ContainsExternalSource(path) {
			return nil, contract.NewError(contract.CodePermissionDenied, identity, err)
		}
		name = path
	} else if relative == "." {
		return nil, contract.NewError(contract.CodePermissionDenied, identity, err)
	}
	result, err := lookup(ctx, semanticindex.Query{File: name, Offset: *args.ByteOffset,
		IncludeDeclaration: args.IncludeDeclaration == nil || *args.IncludeDeclaration}, references)
	if err == nil || errors.Is(err, semanticindex.ErrUnsupported) {
		// The facts match an offset by byte containment. Refuse a position
		// that the native route refuses before it can select an identifier
		// or become an unsupported query.
		if positionErr := s.validateSavedPosition(ctx, identity, inputs, path, *args.ByteOffset, snapshot); positionErr != nil {
			// A profile can resolve definitions into vendor even when its
			// filters deny reads for origin positions there. Preserve the
			// index's vendor refusal without granting any origin read.
			vendorRefusal := errors.Is(err, semanticindex.ErrUnsupported) &&
				s.selection.VendorRoot != "" && watch.Within(s.selection.VendorRoot, path)
			if !vendorRefusal || !codeIs(positionErr, contract.CodePermissionDenied) {
				return nil, positionErr
			}
		}
	}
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
		path, ok := s.selection.SourceLocation(s.root, span.File)
		if !ok && span.File == result.DependencyDeclaration {
			var external bool
			path, external = strings.CutPrefix(span.File, "external:")
			path = filepath.FromSlash(path)
			ok = external && filepath.IsAbs(path) && filepath.Clean(path) == path
		}
		if !ok {
			return nil, contract.NewError(contract.CodeIndexQuery, identity, nil)
		}
		location := indexLocation{URI: watch.PathURI(path),
			Range: indexRange{Start: indexPoint{Line: span.StartLine, Character: span.StartColumn},
				End: indexPoint{Line: span.EndLine, Character: span.EndColumn}}}
		if args.LineDirectives {
			location.LineDirective, err = directives.target(path, location.Range)
			if err != nil {
				return nil, directiveError(identity, err)
			}
		}
		locations = append(locations, location)
	}
	return locations, nil
}

// validateSavedPosition reads the origin file through the generation's read
// authority and applies the native position rules: the offset must lie in the
// file and must not split a UTF-8 code point or a CRLF line ending. The bytes
// must match the generation's inventory, which a latest query's checkout proof
// verifies afterwards. For a latest query, a file that no longer matches is
// not ready: the successor generation will read it. For a historical query
// the snapshot can no longer be checked against the saved bytes, which is
// what a superseded generation reports, so the batch is stale.
func (s *indexedSession) validateSavedPosition(ctx context.Context, identity contract.Identity, inputs *lineDirectiveInputs, path string, offset int, historical bool) error {
	if inputs == nil {
		return contract.NewError(contract.CodeBackendFailure, identity, errors.New("indexed generation has no read authority"))
	}
	// The inventory already admitted the file under this budget.
	source, err := watch.ReadSelectedSource(ctx, inputs.options, inputs.inventory, path, s.pool.maxBytes)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		code := contract.CodeNotReady
		switch typed, ok := errors.AsType[*contract.Error](err); {
		case historical && (errors.Is(err, safefs.ErrChanged) || errors.Is(err, fs.ErrNotExist)):
			code = contract.CodeStaleGeneration
		case ok:
			code = typed.Data().Code
		case errors.Is(err, safefs.ErrTooLarge):
			code = contract.CodeResourceExhausted
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, watch.ErrUnobservedSource), errors.Is(err, safefs.ErrNotRegular):
			code = contract.CodePermissionDenied
		}
		return contract.NewError(code, identity, err)
	}
	if _, err := keeper.UTF16Position(source.Data, offset); err != nil {
		return contract.NewError(contract.CodeInvalidConfiguration, identity, err)
	}
	return nil
}

// directiveError keeps the request identity on a budget or cancellation
// failure from the line directive mapper.
func directiveError(identity contract.Identity, err error) error {
	if errors.Is(err, errLineDirectiveBudget) {
		return contract.NewError(contract.CodeResourceExhausted, identity, err)
	}
	return err
}
