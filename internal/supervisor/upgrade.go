package supervisor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"github.com/go-extras/goplsd/internal/backend"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/localipc"
	"github.com/go-extras/goplsd/internal/safefs"
)

// Candidate is a fully qualified, private snapshot of an installed binary and
// manifest. The caller must Close it; successful application transfers ownership
// to the pool, so that Close then leaves the selected executable available.
type Candidate struct {
	mu         sync.Mutex
	pool       *Pool
	dir        string
	executable *backend.Executable
	manifest   string
	adopted    bool
	closed     bool
	removed    bool
}

func (c *Candidate) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.adopted {
		return nil
	}
	return c.removeLocked()
}

func (c *Candidate) remove() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.removeLocked()
}

func (c *Candidate) removeLocked() error {
	if c.removed {
		return nil
	}
	// Discard is irrevocable even when filesystem cleanup needs a later retry.
	// Releasing preparation cannot make this incomplete snapshot applicable.
	c.closed = true
	c.pool.mu.Lock()
	if c.pool.prepared == c {
		c.pool.prepared = nil
	}
	c.pool.mu.Unlock()
	if err := c.pool.removeCandidateDir(c.dir); err != nil {
		return err
	}
	c.removed = true
	c.pool.mu.Lock()
	delete(c.pool.candidates, c)
	c.pool.mu.Unlock()
	return nil
}

// Retry discarded copies before allocating another one. A persistent cleanup
// failure therefore retains a bounded backlog rather than filling the runtime
// directory with successive full executable snapshots.
func (p *Pool) retryCandidateCleanup(ctx context.Context) error {
	p.mu.Lock()
	candidates := make([]*Candidate, 0, len(p.candidates))
	for candidate := range p.candidates {
		candidates = append(candidates, candidate)
	}
	p.mu.Unlock()
	for _, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return err
		}
		candidate.mu.Lock()
		var err error
		if candidate.closed {
			err = candidate.removeLocked()
		}
		candidate.mu.Unlock()
		if err != nil {
			return failure(contract.CodeResourceExhausted, contract.Identity{}, err)
		}
	}
	return nil
}

// PrepareUpgrade completes all installation I/O and qualification before the
// service stops admission or drains leases. Subsequent changes at the original
// installation paths cannot invalidate this private snapshot. A pool admits
// only one preparation or unapplied candidate at a time.
func (p *Pool) PrepareUpgrade(ctx context.Context, executablePath, manifestPath string) (_ *Candidate, resultErr error) {
	if !filepath.IsAbs(executablePath) || !filepath.IsAbs(manifestPath) {
		return nil, failure(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
	}
	p.mu.Lock()
	if p.closed || p.upgrading || p.preparing || p.prepared != nil {
		p.mu.Unlock()
		return nil, failure(contract.CodeNotReady, contract.Identity{}, nil)
	}
	p.wg.Add(1)
	p.preparing = true
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.preparing = false
		p.mu.Unlock()
		p.wg.Done()
	}()
	if err := p.retryCandidateCleanup(ctx); err != nil {
		return nil, err
	}
	selected, err := backend.InspectManagedExecutable(ctx, executablePath, manifestPath, []string{"GOTELEMETRY=off"})
	if err != nil {
		return nil, err
	}
	dir, err := localipc.TempDir(p.options.RuntimeDir, "candidate-")
	if err != nil {
		return nil, err
	}
	candidate := &Candidate{pool: p, dir: dir}
	p.mu.Lock()
	if p.candidates == nil {
		p.candidates = make(map[*Candidate]struct{})
	}
	p.candidates[candidate] = struct{}{}
	p.mu.Unlock()
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, candidate.remove())
		}
	}()
	binary := filepath.Join(dir, filepath.Base(selected.Path()))
	manifest := binary + ".manifest.json"
	if err := copyCandidateFile(ctx, selected.Path(), binary, 256<<20, 0o700); err != nil {
		return nil, err
	}
	if err := copyCandidateFile(ctx, manifestPath, manifest, 8192, 0o600); err != nil {
		return nil, err
	}
	qualified, err := backend.InspectManagedExecutable(ctx, binary, manifest, []string{"GOTELEMETRY=off"})
	if err != nil {
		return nil, err
	}
	if qualified.SHA256() != selected.SHA256() {
		return nil, failure(contract.CodeUnsupportedBackend, contract.Identity{}, errors.New("upgrade source changed during preparation"))
	}
	candidate.executable, candidate.manifest = qualified, manifest
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, failure(contract.CodeNotReady, contract.Identity{}, nil)
	}
	p.prepared = candidate
	return candidate, nil
}

func copyCandidateFile(ctx context.Context, source, destination string, maximum int64, mode os.FileMode) (resultErr error) {
	root, err := safefs.OpenRoot(filepath.Dir(source))
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	content, _, err := safefs.ReadFile(ctx, root, filepath.Base(source), maximum)
	if err != nil {
		return err
	}
	// #nosec G703 -- Destination is a fresh child of this pool's private candidate directory.
	if err := os.WriteFile(destination, content, 0o600); err != nil {
		return err
	}
	if err := localipc.SecureFile(destination); err != nil {
		return err
	}
	// #nosec G302 G703 -- The qualified backend needs owner execute permission; its protected directory and owner ACL remain intact.
	return os.Chmod(destination, mode)
}

func (c *Candidate) inspect(ctx context.Context) (*backend.Executable, error) {
	if err := c.executable.Verify(ctx, c.executable.Path()); err != nil {
		return nil, err
	}
	return backend.InspectManagedExecutable(ctx, c.executable.Path(), c.manifest, []string{"GOTELEMETRY=off"})
}

// ApplyUpgrade rechecks the prepared pair before and after drain. Failures after
// drain retain the old executable selection, but cannot resurrect closed leases.
// The service serializes manager admission and context re-resolution around it.
func (p *Pool) ApplyUpgrade(ctx context.Context, candidate *Candidate) error {
	if candidate == nil || candidate.pool != p {
		return failure(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
	}
	candidate.mu.Lock()
	defer candidate.mu.Unlock()
	if candidate.closed || candidate.adopted {
		return failure(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
	}
	if _, err := candidate.inspect(ctx); err != nil {
		return err
	}
	p.mu.Lock()
	if p.closed || p.upgrading {
		p.mu.Unlock()
		return failure(contract.CodeNotReady, contract.Identity{}, nil)
	}
	p.upgrading = true
	p.wg.Add(1)
	entries := make([]*entry, 0, len(p.entries))
	for _, e := range p.entries {
		entries = append(entries, e)
	}
	p.mu.Unlock()
	defer func() { p.mu.Lock(); p.upgrading = false; p.mu.Unlock(); p.wg.Done() }()
	var drains sync.WaitGroup
	results := make([]error, len(entries))
	for i, e := range entries {
		drains.Go(func() {
			select {
			case <-ctx.Done():
				results[i] = ctx.Err()
				return
			case <-e.ready:
			}
			if e.process != nil {
				results[i] = e.process.stop(ctx)
				if results[i] == nil && !channelClosed(e.process.done) {
					results[i] = failure(contract.CodeNotReady, contract.Identity{}, nil)
				}
			}
		})
	}
	drains.Wait()
	if err := errors.Join(append(results, ctx.Err())...); err != nil {
		return err
	}
	replacement, err := candidate.inspect(ctx)
	if err != nil {
		return err
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return failure(contract.CodeNotReady, contract.Identity{}, nil)
	}
	old := p.ownedCandidate
	p.options.Executable, p.options.Manifest = replacement.Path(), candidate.manifest
	p.executable = replacement
	p.identity = backend.PrivateVariant + ":" + replacement.SHA256()
	p.ownedCandidate = candidate
	p.prepared = nil
	candidate.adopted = true
	p.entries = make(map[string]*entry)
	p.mu.Unlock()
	if old != nil {
		// Cleanup is after commit and all old processes have finished. A failed
		// removal stays tracked for Pool.Close instead of undoing a live selection.
		if err := old.remove(); err != nil {
			p.mu.Lock()
			p.cleanupErr = errors.Join(p.cleanupErr, err)
			p.mu.Unlock()
		}
	}
	return nil
}

// Upgrade is the standalone prepare/apply convenience. Services use the two
// phases to prepare before their own manager admission and lease drain.
func (p *Pool) Upgrade(ctx context.Context, executable, manifest string) (resultErr error) {
	candidate, err := p.PrepareUpgrade(ctx, executable, manifest)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, candidate.Close()) }()
	return p.ApplyUpgrade(ctx, candidate)
}
