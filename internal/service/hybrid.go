package service

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/editguard"
	"github.com/go-extras/goplsd/internal/keeper"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/watch"
	"github.com/go-extras/goplsd/internal/workspace"
)

const (
	hybridDefinition   = "goplsd_definition"
	hybridReferences   = "goplsd_references"
	hybridInstructions = "Use goplsd_definition and goplsd_references for latest saved Go files. Results state which engine and scope were used. Use goplsd_index_batch, when advertised, for one consistent indexed batch or a historical snapshot. Native Go tools keep their normal semantics."
)

//go:embed hybrid_catalog.json
var hybridCatalog []byte

// engineCatalog has the tools that only the embedded core offers. All of them
// are on by default.
//
//go:embed engine_catalog.json
var engineCatalog []byte

// engineOverrides has the tools of hybridCatalog that the embedded core offers
// with other arguments.
//
//go:embed engine_overrides.json
var engineOverrides []byte

var defaultHybridNativeTools = []string{"go_diagnostics", "go_file_context", "go_package_api", "go_rename_symbol", "go_search", "go_symbol_references", "go_workspace"}

type hybridBinding struct {
	service    *Service
	resolved   workspace.Context
	native     manager.Spec
	index      *checkedBinding
	indexTags  []string
	nativeTags []string
	clientID   string
	tools      []*mcp.Tool
}

type hybridResult struct {
	Engine    string          `json:"engine"`
	Coverage  string          `json:"coverage"`
	Scope     hybridScope     `json:"scope"`
	Locations []indexLocation `json:"locations"`
}

type hybridScope struct {
	SavedFiles  bool     `json:"savedFiles"`
	MainModules int      `json:"mainModules"`
	TestScope   string   `json:"testScope"`
	GOOS        string   `json:"goos"`
	GOARCH      string   `json:"goarch"`
	CGOEnabled  bool     `json:"cgoEnabled"`
	BuildTags   []string `json:"buildTags,omitempty"`
}

func (b *hybridBinding) prepareCatalog() error {
	var settings map[string]bool
	if raw := b.resolved.Profile.Settings["mcpTools"]; raw != nil {
		if err := json.Unmarshal(raw, &settings); err != nil {
			return failure(contract.CodeInvalidConfiguration, err)
		}
	}
	var catalog, engineTools, overrides []*mcp.Tool
	if err := json.Unmarshal(hybridCatalog, &catalog); err != nil {
		return failure(contract.CodeUnsupportedBackend, err)
	}
	if b.service.embedded {
		if err := json.Unmarshal(engineCatalog, &engineTools); err != nil {
			return failure(contract.CodeUnsupportedBackend, err)
		}
		if err := json.Unmarshal(engineOverrides, &overrides); err != nil {
			return failure(contract.CodeUnsupportedBackend, err)
		}
		catalog = slices.DeleteFunc(catalog, func(old *mcp.Tool) bool {
			return slices.ContainsFunc(overrides, func(tool *mcp.Tool) bool { return tool.Name == old.Name })
		})
		catalog = append(append(catalog, overrides...), engineTools...)
		slices.SortFunc(catalog, func(x, y *mcp.Tool) int { return strings.Compare(x.Name, y.Name) })
	}
	for _, tool := range catalog {
		if _, err := editguard.Classify(tool.Name); err != nil {
			return failure(contract.CodeUnsupportedBackend, err)
		}
		enabled, explicit := settings[tool.Name]
		if !explicit {
			enabled = slices.Contains(defaultHybridNativeTools, tool.Name) || slices.Contains(engineTools, tool)
		}
		if enabled {
			// The catalog is from the private v0.24 backend. The embedded
			// v0.25 core marks all these tools read-only, including tools
			// that propose edits. Keep the edit guard's checks above.
			if b.service.embedded {
				tool.Annotations = &mcp.ToolAnnotations{ReadOnlyHint: true}
			}
			b.tools = append(b.tools, tool)
		}
	}
	return nil
}

func (b *hybridBinding) check(ctx context.Context) error {
	return b.service.checkResolution(ctx, b.resolved)
}

func (b *hybridBinding) InitializeResult(ctx context.Context) (*mcp.InitializeResult, manager.Metadata, error) {
	if err := b.check(ctx); err != nil {
		return nil, manager.Metadata{}, err
	}
	return &mcp.InitializeResult{Instructions: hybridInstructions}, manager.Metadata{}, nil
}

func (b *hybridBinding) ListTools(ctx context.Context, params *mcp.ListToolsParams, sequence uint64) (*mcp.ListToolsResult, manager.Metadata, error) {
	if sequence != 0 || params != nil && params.Cursor != "" {
		return nil, manager.Metadata{}, failure(contract.CodeInvalidConfiguration, nil)
	}
	if err := b.check(ctx); err != nil {
		return nil, manager.Metadata{}, err
	}
	tools := []*mcp.Tool{
		{Name: hybridDefinition, InputSchema: indexedQuerySchema("", false, false), Description: "Find the latest saved-file definition with the shared index or a qualified native fallback."},
		{Name: hybridReferences, InputSchema: indexedQuerySchema("", true, false), Description: "Find latest saved-file references. A qualified native fallback runs only when it can preserve the requested scope."},
	}
	if b.index != nil {
		tools = append(tools, indexedBatchTool())
	}
	return &mcp.ListToolsResult{Tools: append(tools, b.tools...)}, manager.Metadata{}, nil
}

func (b *hybridBinding) Release() error {
	if b.index == nil {
		return nil
	}
	return b.index.Release()
}

func (b *hybridBinding) PinDelivery(ctx context.Context, meta manager.Metadata) (context.Context, func(), error) {
	if b.index == nil {
		return nil, nil, failure(contract.CodeStaleGeneration, nil)
	}
	return b.index.PinDelivery(ctx, meta)
}

func (b *hybridBinding) CallTool(ctx context.Context, params *mcp.CallToolParams, sequence uint64) (*mcp.CallToolResult, manager.Metadata, error) {
	result, meta, temporary, err := b.CallScopedTool(ctx, params, sequence)
	if temporary != nil {
		err = errors.Join(err, temporary.Release())
	}
	return result, meta, err
}

func (b *hybridBinding) CallScopedTool(ctx context.Context, params *mcp.CallToolParams, sequence uint64) (*mcp.CallToolResult, manager.Metadata, bridge.Binding, error) {
	zero := manager.Metadata{}
	if params == nil {
		return nil, zero, nil, failure(contract.CodeInvalidConfiguration, nil)
	}
	if params.Name == indexBatch {
		if b.index == nil {
			return nil, zero, nil, failure(contract.CodeIndexProfile, nil)
		}
		result, meta, err := b.index.CallTool(ctx, params, sequence)
		return result, meta, nil, err
	}
	if params.Name != hybridDefinition && params.Name != hybridReferences {
		if _, err := editguard.Classify(params.Name); err != nil {
			return nil, zero, nil, err
		}
		if !slices.ContainsFunc(b.tools, func(tool *mcp.Tool) bool { return tool.Name == params.Name }) {
			return nil, zero, nil, failure(contract.CodeUnsupportedBackend, nil)
		}
		return b.callNative(ctx, params, sequence, nil)
	}

	query, err := decodeHybridNavigation(params)
	if err != nil {
		return nil, zero, nil, err
	}
	if b.index != nil {
		indexCall := *params
		indexCall.Name = indexDefinition
		if query.References {
			indexCall.Name = indexReferences
		}
		result, meta, err := b.index.CallTool(ctx, &indexCall, sequence)
		unsupported := codeIs(err, contract.CodeIndexQuery)
		query.RequireNoTests = unsupported && !b.resolved.Profile.IndexTests
		if err == nil || unsupported {
			if validateErr := b.index.lease.ValidateSavedPosition(ctx, meta, query); validateErr != nil {
				return nil, meta, nil, validateErr
			}
		}
		// A nonzero minimum sequence is in the index's sequence domain and
		// cannot be tested against a separate native keeper's sequence.
		if !unsupported || sequence != 0 {
			if err == nil {
				if result == nil {
					return nil, meta, nil, failure(contract.CodeBackendFailure, nil)
				}
				indexed, ok := result.StructuredContent.(indexResult)
				if !ok {
					return nil, meta, nil, failure(contract.CodeBackendFailure, nil)
				}
				result.StructuredContent = b.navigationResult(indexed.Engine, indexed.Coverage, indexed.Locations, !indexed.Scope.Tests)
			}
			return result, meta, nil, err
		}
	}
	return b.callNative(ctx, params, sequence, &query)
}

func (b *hybridBinding) callNative(ctx context.Context, params *mcp.CallToolParams, sequence uint64, query *manager.SavedNavigation) (*mcp.CallToolResult, manager.Metadata, bridge.Binding, error) {
	zero := manager.Metadata{}
	payload, err := json.Marshal(params)
	if err != nil {
		return nil, zero, nil, failure(contract.CodeInvalidConfiguration, err)
	}
	finish, err := b.service.admitOperation(ctx)
	if err != nil {
		return nil, zero, nil, err
	}
	defer finish()
	if err := b.check(ctx); err != nil {
		return nil, zero, nil, err
	}
	releaseRecord, err := b.service.holdResolution(b.resolved)
	if err != nil {
		return nil, zero, nil, err
	}
	defer releaseRecord()
	lease, err := b.service.manager.AcquireForRequest(ctx, b.native, b.clientID, int64(len(payload)))
	if err != nil {
		return nil, zero, nil, err
	}
	borrowed := &checkedBinding{service: b.service, resolved: b.resolved, lease: lease}
	if err := b.check(ctx); err != nil {
		return nil, zero, borrowed, err
	}
	var result *mcp.CallToolResult
	var meta manager.Metadata
	if query == nil {
		result, meta, err = lease.CallTool(ctx, params, sequence)
	} else {
		var locations []keeper.Location
		locations, meta, err = lease.NavigateSaved(ctx, *query, sequence)
		if err == nil {
			converted := make([]indexLocation, 0, len(locations))
			for _, location := range locations {
				converted = append(converted, indexLocation{URI: location.URI, Range: indexRange{
					Start: indexPoint{Line: location.Range.Start.Line, Character: location.Range.Start.Character},
					End:   indexPoint{Line: location.Range.End.Line, Character: location.Range.End.Character},
				}})
			}
			result = &mcp.CallToolResult{Content: []mcp.Content{}, StructuredContent: b.navigationResult(b.fallbackEngine(), "native-workspace", converted, query.RequireNoTests)}
		}
	}
	if err == nil {
		err = b.check(ctx)
	}
	return result, meta, borrowed, err
}

func decodeHybridNavigation(params *mcp.CallToolParams) (manager.SavedNavigation, error) {
	var args indexArguments
	references := params.Name == hybridReferences
	payload, err := json.Marshal(params.Arguments)
	if err == nil {
		err = decodeIndexArguments(payload, &args)
	}
	// A native fallback cannot report line directive targets, so the hybrid
	// tools do not offer them; the strict indexed batch does.
	if err != nil || args.ByteOffset == nil || *args.ByteOffset < 0 || !references && args.IncludeDeclaration != nil || args.LineDirectives {
		return manager.SavedNavigation{}, failure(contract.CodeInvalidConfiguration, err)
	}
	if path, err := watch.URIPath(args.URI); err != nil || filepath.Ext(path) != ".go" {
		return manager.SavedNavigation{}, failure(contract.CodeInvalidConfiguration, err)
	}
	return manager.SavedNavigation{URI: args.URI, ByteOffset: *args.ByteOffset, References: references,
		IncludeDeclaration: args.IncludeDeclaration == nil || *args.IncludeDeclaration}, nil
}

// fallbackEngine names the semantic engine that answers a query the index
// refuses: the in-process engine, or a backend process.
func (b *hybridBinding) fallbackEngine() string {
	if b.service.embedded {
		return "goplsd-engine"
	}
	return "native-gopls"
}

func (b *hybridBinding) navigationResult(engine, coverage string, locations []indexLocation, excludesTests bool) hybridResult {
	tests := "native-workspace"
	if b.index != nil {
		tests = "included"
		if excludesTests {
			tests = "excluded"
		}
	}
	profile := b.resolved.Profile
	tags := b.indexTags
	if engine == b.fallbackEngine() {
		tags = b.nativeTags
	}
	return hybridResult{Engine: engine, Coverage: coverage, Locations: locations,
		Scope: hybridScope{SavedFiles: true, MainModules: len(b.resolved.Modules), TestScope: tests,
			GOOS: profile.GOOS, GOARCH: profile.GOARCH, CGOEnabled: profile.CGO == "1", BuildTags: tags}}
}

func codeIs(err error, code contract.Code) bool {
	typed, ok := errors.AsType[*contract.Error](err)
	return ok && typed.Data().Code == code
}
