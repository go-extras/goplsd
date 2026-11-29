package supervisor

import (
	"context"
	"path/filepath"

	"github.com/go-extras/goplsd/internal/backend"
	"github.com/go-extras/goplsd/internal/contract"
)

// Upgrade qualifies the replacement before draining anything. Failed
// qualification preserves every live keeper. A drain failure keeps the old
// executable selection; closed sessions can be reconstructed on that version.
// The service owner serializes this with manager drain/re-resolution so new
// context fingerprints use Identity() after publication.
func (p *Pool) Upgrade(ctx context.Context, executablePath, manifestPath string) error {
	if !filepath.IsAbs(executablePath) || !filepath.IsAbs(manifestPath) {
		return failure(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
	}
	replacement, err := backend.InspectManagedExecutable(ctx, executablePath, manifestPath, []string{"GOTELEMETRY=off"})
	if err != nil {
		return err
	}
	p.mu.Lock()
	if p.closed || p.upgrading {
		p.mu.Unlock()
		return failure(contract.CodeNotReady, contract.Identity{}, nil)
	}
	p.upgrading = true
	entries := make([]*entry, 0, len(p.entries))
	for _, entry := range p.entries {
		entries = append(entries, entry)
	}
	p.mu.Unlock()
	defer func() { p.mu.Lock(); p.upgrading = false; p.mu.Unlock() }()
	for _, entry := range entries {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-entry.ready:
		}
		if entry.process != nil {
			if err := entry.process.stop(ctx); err != nil {
				return err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Repeat verification after drain; a replacement that changed meanwhile is
	// not published. This also refuses a partially installed binary/manifest.
	if err := replacement.Verify(ctx, executablePath); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return failure(contract.CodeNotReady, contract.Identity{}, nil)
	}
	p.options.Executable, p.options.Manifest = executablePath, manifestPath
	p.executable = replacement
	p.identity = backend.PrivateVariant + ":" + replacement.SHA256()
	p.entries = make(map[string]*entry)
	return nil
}
