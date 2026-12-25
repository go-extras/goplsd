package project

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/filelock"
)

const (
	SchemaVersion = 2
	registryLimit = 4 << 20
	projectLimit  = 4096
)

// Registry has no resident-context ownership. Each operation reloads state
// under an interprocess lock; optimistic revisions reject conflicting updates.
type Registry struct {
	directory string
	local     chan struct{}
	replace   func(*os.Root, string) error
	sync      func(*os.Root) error
}

type diskProject struct {
	Config
	ID           string `json:"id"`
	ResolvedRoot string `json:"resolvedRoot"`
	Revision     uint64 `json:"revision"`
}

type diskState struct {
	Version  int           `json:"version"`
	Projects []diskProject `json:"projects"`
}

// Open prepares an owner-only configuration directory. It loads no project.
func Open(directory string) (*Registry, error) {
	if !platformSupported() {
		return nil, registryError(contract.CodeUnsupportedBackend, nil)
	}
	abs, err := filepath.Abs(directory)
	if err != nil || directory == "" {
		return nil, registryError(contract.CodeInvalidConfiguration, err)
	}
	// Resolve the parent only: system aliases such as Darwin's /var are valid,
	// but a symlink substituted for the private registry directory is not.
	parent, err := CanonicalPath(filepath.Dir(abs))
	if err != nil {
		return nil, registryError(contract.CodePermissionDenied, err)
	}
	abs = filepath.Join(parent, filepath.Base(abs))
	if err := ensureDirectory(abs); err != nil {
		return nil, registryError(contract.CodePermissionDenied, err)
	}
	r := &Registry{directory: abs, local: make(chan struct{}, 1), replace: replaceState, sync: syncDirectory}
	return r, nil
}

// Add is idempotent for equivalent resolved roots and settings.
func (r *Registry) Add(ctx context.Context, config Config) (Project, error) {
	return r.add(ctx, config, nil, nil)
}

// AddAfter adds a registration that follows from all the others, as List has
// returned them. It fails if one of them has changed or is new. With a worktree,
// it is like AddWorktree.
func (r *Registry) AddAfter(ctx context.Context, known []Project, config Config, worktree *Worktree) (Project, error) {
	return r.add(ctx, config, worktree, func(projects []diskProject) bool {
		return len(projects) == len(known) && !slices.ContainsFunc(projects, func(p diskProject) bool {
			return !slices.ContainsFunc(known, func(k Project) bool { return k.ID == p.ID && k.Revision == p.Revision })
		})
	})
}

func (r *Registry) add(ctx context.Context, config Config, worktree *Worktree, current func([]diskProject) bool) (result Project, err error) {
	config, err = Validate(config)
	if err != nil {
		return Project{}, err
	}
	resolved, err := CanonicalPath(config.Root)
	if err != nil {
		return Project{}, registryError(contract.CodeInvalidConfiguration, err)
	}
	err = r.transaction(ctx, func(state *diskState) (bool, error) {
		for _, existing := range state.Projects {
			if samePath(existing.ResolvedRoot, resolved) {
				comparison := config
				comparison.Root = existing.Root // Preserve the first user-facing alias.
				if !reflect.DeepEqual(existing.Config, comparison) {
					return false, conflict(existing, 0, "root_settings")
				}
				result = snapshot(existing)
				if worktree == nil {
					return false, r.dropNote(existing.ID) // Now somebody wants it.
				}
				return false, nil
			}
		}
		if current != nil && !current(state.Projects) {
			return false, registryError(contract.CodeStaleGeneration, nil)
		}
		if len(state.Projects) >= projectLimit {
			return false, registryError(contract.CodeResourceExhausted, nil)
		}
		created := diskProject{Config: config, ID: "p-" + rand.Text(), ResolvedRoot: resolved, Revision: 1}
		state.Projects = append(state.Projects, created)
		if worktree != nil {
			// A note without its registration does no harm, but not the reverse.
			if err := r.note(state, created.ID, *worktree); err != nil {
				return false, err
			}
		}
		result = snapshot(created)
		return true, nil
	})
	return result, err
}

// List returns detached records; unavailable roots retain their registrations.
func (r *Registry) List(ctx context.Context) ([]Project, error) {
	result, err := r.records(ctx, true)
	if err != nil {
		return result, err
	}
	// A root on a volume that does not answer must not hold the lock.
	for i := range result {
		result[i].Available = available(result[i].ResolvedRoot)
	}
	if err := ctx.Err(); err != nil {
		return nil, registryContextError(err)
	}
	return result, nil
}

// Registrations returns the records without a look at their roots. It does not
// tell which ones are available. An entry of the first registry format can have
// no resolved root yet.
func (r *Registry) Registrations(ctx context.Context) ([]Project, error) {
	return r.records(ctx, false)
}

func (r *Registry) records(ctx context.Context, resolve bool) ([]Project, error) {
	result := []Project{}
	err := r.locked(ctx, resolve, func(state *diskState) (bool, error) {
		for _, entry := range state.Projects {
			result = append(result, record(entry))
		}
		sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
		return false, nil
	})
	return result, err
}

// Get selects a stable opaque registration identifier.
func (r *Registry) Get(ctx context.Context, id string) (result Project, err error) {
	err = r.transaction(ctx, func(state *diskState) (bool, error) {
		for _, entry := range state.Projects {
			if entry.ID == id {
				result = snapshot(entry)
				return false, nil
			}
		}
		return false, registryError(contract.CodeUnknownContext, nil)
	})
	return result, err
}

// Update validates before writing and requires the caller's observed revision.
func (r *Registry) Update(ctx context.Context, id string, expectedRevision uint64, config Config) (result Project, err error) {
	config, err = Validate(config)
	if err != nil {
		return Project{}, err
	}
	resolved, err := CanonicalPath(config.Root)
	if err != nil {
		return Project{}, registryError(contract.CodeInvalidConfiguration, err)
	}
	err = r.transaction(ctx, func(state *diskState) (bool, error) {
		index := -1
		for i, entry := range state.Projects {
			if entry.ID == id {
				index = i
			} else if samePath(entry.ResolvedRoot, resolved) {
				return false, conflict(entry, expectedRevision, "root_registered")
			}
		}
		if index < 0 {
			return false, registryError(contract.CodeUnknownContext, nil)
		}
		entry := &state.Projects[index]
		if expectedRevision == 0 || entry.Revision != expectedRevision {
			return false, conflict(*entry, expectedRevision, "revision")
		}
		if reflect.DeepEqual(entry.Config, config) && entry.ResolvedRoot == resolved {
			result = snapshot(*entry)
			return false, nil
		}
		if entry.Revision == ^uint64(0) {
			return false, registryError(contract.CodeResourceExhausted, nil)
		}
		entry.Config, entry.ResolvedRoot = config, resolved
		entry.Revision++
		result = snapshot(*entry)
		return true, nil
	})
	return result, err
}

// Remove deletes registration metadata only. The management owner reports and
// retires its own live leases; this method never touches a repository or cache.
func (r *Registry) Remove(ctx context.Context, id string, expectedRevision uint64) (result Project, err error) {
	err = r.transaction(ctx, func(state *diskState) (bool, error) {
		for i, entry := range state.Projects {
			if entry.ID != id {
				continue
			}
			if expectedRevision == 0 || entry.Revision != expectedRevision {
				return false, conflict(entry, expectedRevision, "revision")
			}
			result = snapshot(entry)
			state.Projects = append(state.Projects[:i], state.Projects[i+1:]...)
			return true, nil
		}
		return false, registryError(contract.CodeUnknownContext, nil)
	})
	return result, err
}

func (r *Registry) transaction(ctx context.Context, update func(*diskState) (bool, error)) error {
	return r.locked(ctx, true, update)
}

func (r *Registry) locked(parent context.Context, resolve bool, update func(*diskState) (bool, error)) (err error) {
	committed := false
	// This outermost cleanup also classifies unlock/close failures that happen
	// after successful publication. Callers must retire the committed leases.
	defer func() {
		if committed && err != nil {
			err = &CommittedError{cause: contract.NewError(contract.CodeBackendFailure, contract.Identity{}, err)}
		}
	}()
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	// Hand off directly between callers of this registry. Otherwise a burst of
	// lookups can pay the file lock's polling delay once per caller. Other
	// handles and processes still synchronize through the exclusive lock below.
	select {
	case r.local <- struct{}{}:
		defer func() { <-r.local }()
	case <-ctx.Done():
		return registryContextError(ctx.Err())
	}
	if err := ensureDirectory(r.directory); err != nil {
		return registryError(contract.CodePermissionDenied, err)
	}
	root, err := os.OpenRoot(r.directory)
	if err != nil {
		return registryError(contract.CodePermissionDenied, err)
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	lock, err := openRegistryLock(root)
	if err != nil {
		return registryError(contract.CodePermissionDenied, err)
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	for {
		if err := ctx.Err(); err != nil {
			return registryContextError(err)
		}
		acquired, lockErr := filelock.TryLock(lock)
		if lockErr != nil {
			return registryError(contract.CodeBackendFailure, lockErr)
		}
		if acquired {
			break
		}
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return registryContextError(ctx.Err())
		case <-timer.C:
		}
	}
	defer func() { err = errors.Join(err, filelock.Unlock(lock)) }()
	state, migrated, err := readState(root, resolve)
	if err != nil {
		return err
	}
	changed, err := update(&state)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return registryContextError(err)
	}
	if !changed && !migrated {
		return nil
	}
	committed, err = r.writeState(root, state)
	return err
}

// Open existing locks without O_CREATE. On Darwin an openat with O_CREATE
// can return ENOENT while another process creates the same entry. Exclusive
// creation turns that contention into a stable existing-file path, and each
// open still validates ownership, type and file identity.
func openRegistryLock(root *os.Root) (*os.File, error) {
	const name = "registry.lock"
	lock, err := openPrivate(root, name, os.O_RDWR)
	if !errors.Is(err, fs.ErrNotExist) {
		return lock, err
	}
	lock, err = openPrivate(root, name, os.O_RDWR|os.O_CREATE|os.O_EXCL)
	if errors.Is(err, fs.ErrExist) {
		return openPrivate(root, name, os.O_RDWR)
	}
	return lock, err
}

func readState(root *os.Root, resolve bool) (state diskState, migrated bool, err error) {
	file, err := openPrivate(root, "registry.json", os.O_RDONLY)
	if errors.Is(err, fs.ErrNotExist) {
		return diskState{Version: SchemaVersion, Projects: []diskProject{}}, false, nil
	}
	if err != nil {
		return state, false, registryError(contract.CodePermissionDenied, err)
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	data, err := io.ReadAll(io.LimitReader(file, registryLimit+1))
	if err != nil || len(data) > registryLimit {
		return state, false, registryError(contract.CodeInvalidConfiguration, err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&state); err != nil {
		return state, false, registryError(contract.CodeInvalidConfiguration, err)
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return state, false, registryError(contract.CodeInvalidConfiguration, err)
	}
	if state.Version != 1 && state.Version != SchemaVersion || len(state.Projects) > projectLimit {
		return state, false, registryError(contract.CodeInvalidConfiguration, nil)
	}
	seenIDs, seenRoots := map[string]bool{}, map[string]bool{}
	for i := range state.Projects {
		entry := &state.Projects[i]
		config, err := ValidateStored(entry.Config)
		if err != nil || !validName(entry.ID) || seenIDs[entry.ID] {
			return state, false, registryError(contract.CodeInvalidConfiguration, err)
		}
		entry.Config = config
		if state.Version == 1 {
			if entry.ResolvedRoot == "" && resolve {
				entry.ResolvedRoot, err = CanonicalPath(entry.Root)
				if err != nil {
					return state, false, registryError(contract.CodeInvalidConfiguration, err)
				}
			}
			if entry.Revision == 0 {
				entry.Revision = 1
			}
		}
		root := entry.ResolvedRoot
		if root == "" && state.Version == 1 {
			root = filepath.Clean(entry.Root)
		}
		if !filepath.IsAbs(root) || entry.Revision == 0 || seenRoots[pathKey(root)] {
			return state, false, registryError(contract.CodeInvalidConfiguration, nil)
		}
		seenIDs[entry.ID], seenRoots[pathKey(root)] = true, true
	}
	migrated = resolve && state.Version != SchemaVersion
	state.Version = SchemaVersion
	return state, migrated, nil
}

func (r *Registry) writeState(root *os.Root, state diskState) (published bool, err error) {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return false, registryError(contract.CodeResourceExhausted, err)
	}
	data = append(data, '\n')
	if len(data) > registryLimit {
		return false, registryError(contract.CodeResourceExhausted, nil)
	}
	name := "registry-" + rand.Text() + ".tmp"
	file, err := openPrivate(root, name, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return false, registryError(contract.CodeBackendFailure, err)
	}
	defer func() {
		if !published {
			err = errors.Join(err, root.Remove(name))
		}
	}()
	_, writeErr := file.Write(data)
	if writeErr == nil {
		writeErr = file.Sync()
	}
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return false, registryError(contract.CodeBackendFailure, err)
	}
	if err := r.replace(root, name); err != nil {
		return false, registryError(contract.CodeBackendFailure, err)
	}
	published = true
	if err := r.sync(root); err != nil {
		return true, registryError(contract.CodeBackendFailure, err)
	}
	return true, nil
}

func snapshot(entry diskProject) Project {
	p := record(entry)
	p.Available = available(p.ResolvedRoot)
	return p
}

func record(entry diskProject) Project {
	// The entire state belongs to this operation, so maps/slices are already
	// detached from other callers and from future reads of the persistent file.
	return Project{Config: entry.Config, ID: entry.ID, ResolvedRoot: entry.ResolvedRoot, Revision: entry.Revision}
}

func available(root string) bool {
	info, err := os.Stat(root) // #nosec G703 -- Only looks whether a directory that the user has registered exists.
	return err == nil && info.IsDir()
}

func registryError(code contract.Code, cause error) error {
	return contract.NewError(code, contract.Identity{}, cause)
}

func registryContextError(err error) error {
	code := contract.CodeCancelled
	if errors.Is(err, context.DeadlineExceeded) {
		code = contract.CodeTimeout
	}
	return registryError(code, err)
}
