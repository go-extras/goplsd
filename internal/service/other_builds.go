package service

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/sourceview"
	"github.com/go-extras/goplsd/internal/watch"
)

const (
	// maxLeftOutContexts bounds the contexts whose files stay classified.
	maxLeftOutContexts = 16
	maxLeftOutBytes    = 4 << 20
)

// leftOutCache remembers which files the build of a context leaves out. After
// a change, only the changed files are read again.
type leftOutCache struct {
	mu      sync.Mutex
	entries map[string]*leftOutEntry
	clock   uint64
}

type leftOutEntry struct {
	mu       sync.Mutex
	used     uint64
	revision string
	files    *sourceview.LeftOut
}

func (c *leftOutCache) entry(contextID string) *leftOutEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]*leftOutEntry)
	}
	c.clock++
	entry := c.entries[contextID]
	if entry == nil {
		if len(c.entries) >= maxLeftOutContexts {
			oldest := ""
			for id, candidate := range c.entries {
				if oldest == "" || candidate.used < c.entries[oldest].used {
					oldest = id
				}
			}
			delete(c.entries, oldest)
		}
		entry = &leftOutEntry{}
		c.entries[contextID] = entry
	}
	entry.used = c.clock
	return entry
}

// OtherBuilds looks at the files that the build of this context leaves out.
func (b *checkedBinding) OtherBuilds(ctx context.Context, meta manager.Metadata, tool string, arguments json.RawMessage, result *mcp.CallToolResult) (bridge.OtherBuilds, error) {
	finish, err := b.service.admitOperation(ctx)
	if err != nil {
		return bridge.OtherBuilds{}, err
	}
	defer finish()
	options, snapshot, err := b.lease.Inventory(ctx, meta)
	if err != nil {
		return bridge.OtherBuilds{}, err
	}
	read := func(ctx context.Context, paths []string, visit func(string, []byte)) error {
		return watch.ReadSources(ctx, options, snapshot, paths, maxLeftOutBytes, visit)
	}
	files, err := b.leftOutFiles(ctx, read, snapshot)
	if err != nil {
		return bridge.OtherBuilds{}, err
	}
	outcome := sourceview.Outcome{Failed: result.IsError}
	for _, content := range result.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			outcome.Texts = append(outcome.Texts, text.Text)
		}
	}
	supplement, err := files.Supplement(ctx, read, tool, arguments, outcome)
	other := bridge.OtherBuilds{Text: supplement.Text}
	if supplement.Partial != nil {
		other.Partial = &bridge.SourceAnswer{Text: supplement.Partial.Text, CanMiss: supplement.Partial.CanMiss}
	}
	return other, err
}

func (b *checkedBinding) leftOutFiles(ctx context.Context, read sourceview.Read, snapshot watch.Snapshot) (*sourceview.LeftOut, error) {
	entry := b.service.leftOut.entry(b.resolved.ID)
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.files != nil && entry.revision == snapshot.Revision {
		return entry.files, nil
	}
	view, err := sourceView(b.resolved, b.service.config.Limits.MaxFiles)
	if err != nil {
		return nil, err
	}
	saved := make(sourceview.Digests)
	for path, file := range snapshot.Entries {
		if file.Mode.IsRegular() && (filepath.Ext(path) == ".go" || filepath.Base(path) == "go.mod") {
			saved[path] = file.Digest
		}
	}
	files, err := view.LeftOut(ctx, saved, read, entry.files)
	if err != nil {
		return nil, err
	}
	entry.revision, entry.files = snapshot.Revision, files
	return files, nil
}

// OtherBuilds uses the index only if there is one. An answer of the native
// engine comes with a binding of its own.
func (b *hybridBinding) OtherBuilds(ctx context.Context, meta manager.Metadata, tool string, arguments json.RawMessage, result *mcp.CallToolResult) (bridge.OtherBuilds, error) {
	if b.index == nil {
		return bridge.OtherBuilds{}, nil
	}
	return b.index.OtherBuilds(ctx, meta, tool, arguments, result)
}
