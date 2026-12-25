package project

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/go-extras/goplsd/internal/contract"
)

// The notes are not a part of the registry. An older goplsd refuses a registry
// with a field that it does not know, but it can work without the notes.
const worktreeNotes = "worktrees.json"

// Worktree is the directory of a registration that goplsd made on its own and
// that ends with this directory. Usually it is a Git worktree.
type Worktree struct {
	Root         string `json:"root"`
	GitDirectory string `json:"gitDirectory,omitempty"` // what the repository keeps for the worktree
	Volume       string `json:"volume,omitempty"`       // where the file system of any other directory begins
}

type diskWorktrees struct {
	Version   int                 `json:"version"`
	Worktrees map[string]Worktree `json:"worktrees"` // by the ID of the registration
}

// Worktrees returns the noted worktrees by the ID of the registration. It does
// not check that the registrations still exist.
func (r *Registry) Worktrees(ctx context.Context) (found map[string]Worktree, err error) {
	err = r.locked(ctx, false, func(*diskState) (bool, error) {
		found, err = r.readWorktrees()
		return false, err
	})
	return found, err
}

// AddWorktree is Add for a registration that goplsd makes on its own and that
// ends with its directory. RemoveWorktree can remove it. If the registration exists already,
// it stays as it is.
func (r *Registry) AddWorktree(ctx context.Context, config Config, worktree Worktree) (Project, error) {
	return r.add(ctx, config, &worktree, nil)
}

// RemoveWorktree removes a registration of AddWorktree if its worktree is gone.
// It keeps one that somebody changed or added again with Add.
func (r *Registry) RemoveWorktree(ctx context.Context, id string, gone func(Worktree) bool) (result Project, removed bool, err error) {
	err = r.transaction(ctx, func(state *diskState) (bool, error) {
		notes, err := r.readWorktrees()
		if err != nil {
			return false, err
		}
		i := slices.IndexFunc(state.Projects, func(entry diskProject) bool { return entry.ID == id })
		worktree, noted := notes[id]
		if i < 0 || state.Projects[i].Revision != 1 {
			return false, r.dropNote(id)
		}
		if !noted || !gone(worktree) {
			return false, nil
		}
		result, removed = snapshot(state.Projects[i]), true
		state.Projects = slices.Delete(state.Projects, i, i+1)
		return true, nil
	})
	return result, removed, err
}

// note also drops the notes about registrations that do not exist anymore.
func (r *Registry) note(state *diskState, id string, worktree Worktree) error {
	notes, err := r.readWorktrees()
	if err != nil {
		return err
	}
	notes[id] = worktree
	maps.DeleteFunc(notes, func(id string, _ Worktree) bool {
		return !slices.ContainsFunc(state.Projects, func(entry diskProject) bool { return entry.ID == id })
	})
	return r.writeWorktrees(notes)
}

func (r *Registry) dropNote(id string) error {
	notes, err := r.readWorktrees()
	if _, noted := notes[id]; err != nil || !noted {
		return err
	}
	delete(notes, id)
	return r.writeWorktrees(notes)
}

// readWorktrees returns no notes if goplsd cannot use the file. They only
// serve to clean up.
func (r *Registry) readWorktrees() (_ map[string]Worktree, err error) {
	root, err := os.OpenRoot(r.directory)
	if err != nil {
		return nil, registryError(contract.CodePermissionDenied, err)
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	file, err := openPrivate(root, worktreeNotes, os.O_RDONLY)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]Worktree{}, nil
	}
	if err != nil {
		return nil, registryError(contract.CodePermissionDenied, err)
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	data, err := io.ReadAll(io.LimitReader(file, registryLimit+1))
	if err != nil {
		return nil, registryError(contract.CodeBackendFailure, err)
	}
	var notes diskWorktrees
	if len(data) > registryLimit || json.Unmarshal(data, &notes) != nil || notes.Version != 1 || notes.Worktrees == nil {
		return map[string]Worktree{}, nil
	}
	// Without its paths, a worktree would look deleted.
	maps.DeleteFunc(notes.Worktrees, func(_ string, worktree Worktree) bool {
		return !filepath.IsAbs(worktree.Root) || !filepath.IsAbs(worktree.GitDirectory) && !filepath.IsAbs(worktree.Volume)
	})
	return notes.Worktrees, nil
}

func (r *Registry) writeWorktrees(notes map[string]Worktree) (err error) {
	data, err := json.MarshalIndent(diskWorktrees{Version: 1, Worktrees: notes}, "", "  ")
	if err != nil || len(data) > registryLimit {
		return registryError(contract.CodeResourceExhausted, err)
	}
	root, err := os.OpenRoot(r.directory)
	if err != nil {
		return registryError(contract.CodePermissionDenied, err)
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	name := "worktrees-" + rand.Text() + ".tmp"
	file, err := openPrivate(root, name, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return registryError(contract.CodeBackendFailure, err)
	}
	_, err = file.Write(append(data, '\n'))
	if err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err == nil {
		err = root.Rename(name, worktreeNotes)
	}
	if err != nil {
		return registryError(contract.CodeBackendFailure, errors.Join(err, root.Remove(name)))
	}
	// After a crash, a dropped note must not come back.
	if err := r.sync(root); err != nil {
		return registryError(contract.CodeBackendFailure, err)
	}
	return nil
}
