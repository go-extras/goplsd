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
	"slices"

	"github.com/go-extras/goplsd/internal/contract"
)

// The notes are not a part of the registry. An older goplsd refuses a registry
// with a field that it does not know, but it can work without the notes.
const worktreeNotes = "worktrees.json"

// Worktree is the Git worktree of a registration that goplsd made on its own.
type Worktree struct {
	Root         string `json:"root"`
	GitDirectory string `json:"gitDirectory"` // what the repository keeps for the worktree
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

// NoteWorktree remembers the worktree of a registration, and drops the notes
// about registrations that do not exist anymore.
func (r *Registry) NoteWorktree(ctx context.Context, id string, worktree Worktree) error {
	return r.locked(ctx, false, func(state *diskState) (bool, error) {
		notes, err := r.readWorktrees()
		if err != nil {
			return false, err
		}
		known := func(id string) bool {
			return slices.ContainsFunc(state.Projects, func(entry diskProject) bool { return entry.ID == id })
		}
		if !known(id) {
			return false, registryError(contract.CodeUnknownContext, nil)
		}
		notes[id] = worktree
		maps.DeleteFunc(notes, func(id string, _ Worktree) bool { return !known(id) })
		return false, r.writeWorktrees(notes)
	})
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
	if err = errors.Join(err, file.Close()); err == nil {
		err = root.Rename(name, worktreeNotes)
	}
	if err != nil {
		return registryError(contract.CodeBackendFailure, errors.Join(err, root.Remove(name)))
	}
	return nil
}
