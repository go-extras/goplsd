package bridge

import (
	_ "embed"
	"encoding/json"
	"slices"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// native_tools.json is the default catalog of the pinned engine. The service
// tests compare it with a running engine. Update it with
//
//	GOPLSD_UPDATE_CATALOG=1 go test -run TestNativeToolsMatchTheEngine ./internal/service
//
//go:embed native_tools.json
var nativeToolsJSON []byte

var decodeNativeTools = sync.OnceValue(func() []*mcp.Tool {
	var tools []*mcp.Tool
	if err := json.Unmarshal(nativeToolsJSON, &tools); err != nil {
		panic(err) // the embedded file is part of the build
	}
	return tools
})

func nativeTools() []*mcp.Tool { return slices.Clone(decodeNativeTools()) }

// NativeTools lists the engine's default Go tools without a project.
func NativeTools() []*mcp.Tool { return nativeTools() }
