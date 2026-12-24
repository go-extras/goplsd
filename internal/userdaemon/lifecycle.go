package userdaemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"time"

	"github.com/go-extras/goplsd/internal/localipc"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/service"
	"github.com/go-extras/goplsd/internal/supervisor"
)

// Install verifies before changing service state. Installation does not start
// a process; login startup is an explicit option and foreground remains usable.
func (m *Manager) Install(parent context.Context) (status Status, err error) {
	ctx, cancel := context.WithTimeout(parent, operationTimeout)
	defer cancel()
	options, err := selectedOptions(m.options)
	if err != nil {
		return status, err
	}
	options.Environment, err = m.capture(ctx, options.Go, options.Environment)
	if err != nil {
		return status, err
	}
	snapshot, err := m.qualify(ctx, options)
	if err != nil {
		return status, err
	}
	lock, err := m.lock()
	if err != nil {
		return status, err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	if err := m.noPendingActivation(); err != nil {
		return status, err
	}
	state, err := m.load()
	options.Environment = artifactStoreEnvironment(options.Environment, state.Environment, options.DisableArtifactStore)
	if err == nil {
		if state.Active != snapshot || state.RuntimeDir != options.RuntimeDir || state.ConfigDir != options.ConfigDir || state.Go != options.Go || state.Login != options.Login || !slices.Equal(state.Environment, options.Environment) {
			return status, errors.New("installation already exists with different settings; use daemon update or rollback")
		}
		if err := m.verifySnapshot(ctx, snapshot); err != nil {
			return status, err
		}
		if err := m.checkDefinition(state); err != nil {
			return status, err
		}
		if runtime.GOOS != "windows" {
			if err := m.register(ctx, state, false); err != nil {
				return status, err
			}
		} else {
			if _, err := m.loaded(ctx, state); err != nil {
				return status, err
			}
		}
		return m.status(ctx, state), nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return status, err
	}
	owner, err := currentOwner()
	if err != nil {
		return status, err
	}
	state = installation{Schema: schemaVersion, Owner: owner, Platform: runtime.GOOS + "/" + runtime.GOARCH, Label: m.label(), ServiceDir: options.ServiceDir, RuntimeDir: options.RuntimeDir, ConfigDir: options.ConfigDir, Go: options.Go, Environment: options.Environment, Login: options.Login, Active: snapshot, Versions: []Snapshot{snapshot}}
	if runtime.GOOS == "darwin" && !options.Login && m.options.ServiceDir == options.ServiceDir {
		state.ServiceDir = filepath.Join(options.InstallDir, "service")
	}
	// A definition without our state is never adopted, even if its filename
	// happens to match. The user can inspect and remove their own conflict.
	// #nosec G703 -- Checks the deterministic service definition before writing.
	if _, err := os.Lstat(definitionPath(state)); !errors.Is(err, os.ErrNotExist) {
		return status, errors.New("service definition already exists without owned installation state")
	}
	if runtime.GOOS == "darwin" {
		if _, err := m.runner(ctx, "launchctl", "print", domain(state)+"/"+state.Label); err == nil {
			return status, errors.New("launchd label is already loaded without owned installation state")
		}
	}
	if err := localipc.Prepare(state.RuntimeDir); err != nil {
		return status, err
	}
	if err := stoppedLocks(state.RuntimeDir); err != nil {
		return status, fmt.Errorf("runtime directory already belongs to an active service: %w", err)
	}
	if err := localipc.Prepare(state.ConfigDir); err != nil {
		return status, err
	}
	if err := m.stage(ctx, snapshot, options); err != nil {
		return status, err
	}
	if err := m.writeDefinition(state); err != nil {
		return status, err
	}
	if err := m.save(state); err != nil {
		return status, err
	}
	if err := m.register(ctx, state, false); err != nil {
		return m.status(ctx, state), fmt.Errorf("verified installation retained; user-manager registration failed (foreground serve remains available): %w", err)
	}
	return m.status(ctx, state), nil
}

func (m *Manager) Status(ctx context.Context) (Status, error) {
	state, err := m.load()
	if errors.Is(err, os.ErrNotExist) {
		return Status{SchemaVersion: schemaVersion, Platform: runtime.GOOS + "/" + runtime.GOARCH}, nil
	}
	if err != nil {
		return Status{}, err
	}
	return m.status(ctx, state), nil
}

func (m *Manager) status(parent context.Context, state installation) Status {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	result := Status{SchemaVersion: schemaVersion, Installed: true, Platform: state.Platform, Label: state.Label, Domain: domain(state), Definition: definitionPath(state), Login: state.Login, Version: state.Active.Version, Executable: m.binary(state.Active, "goplsd"), Go: state.Go, RuntimeDir: state.RuntimeDir, ConfigDir: state.ConfigDir}
	result.Engine, result.SharePackages = state.Active.embedded(), state.Active.sharePackages()
	if state.Previous != nil {
		result.Previous = state.Previous.Version
	}
	if err := m.verifyInstalled(ctx, state); err != nil {
		result.Recovery = err.Error()
		return result
	}
	if err := m.checkDefinition(state); err != nil {
		result.Recovery = err.Error()
		return result
	}
	loaded, err := m.loaded(ctx, state)
	result.Loaded = loaded
	if err != nil {
		result.ManagerError = err.Error()
	}
	result.Ready = m.probe(ctx, state.RuntimeDir) == nil
	return result
}

func (m *Manager) Start(parent context.Context) (status Status, err error) {
	ctx, cancel := context.WithTimeout(parent, operationTimeout)
	defer cancel()
	lock, err := m.lock()
	if err != nil {
		return status, err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	if err := m.noPendingActivation(); err != nil {
		return status, err
	}
	state, err := m.load()
	if err != nil {
		return status, err
	}
	if err := m.start(ctx, state); err != nil {
		return m.status(ctx, state), err
	}
	return m.status(ctx, state), nil
}

func (m *Manager) Stop(parent context.Context) (status Status, err error) {
	ctx, cancel := context.WithTimeout(parent, operationTimeout)
	defer cancel()
	lock, err := m.lock()
	if err != nil {
		return status, err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	state, err := m.load()
	if errors.Is(err, os.ErrNotExist) {
		return Status{SchemaVersion: schemaVersion}, nil
	}
	if err != nil {
		return status, err
	}
	if err := m.stop(ctx, state); err != nil {
		return m.status(ctx, state), err
	}
	return m.status(ctx, state), nil
}

// Update fully verifies and stages a candidate before draining the old process.
// If activation fails it restores the previous definition/state and attempts a
// bounded restart. Both immutable versions remain available for recovery.
func (m *Manager) Update(parent context.Context) (status Status, err error) {
	ctx, cancel := context.WithTimeout(parent, 2*operationTimeout)
	defer cancel()
	lock, err := m.lock()
	if err != nil {
		return status, err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	old, err := m.load()
	if err != nil {
		return status, err
	}
	if err := m.noPendingActivation(); err != nil {
		return status, err
	}
	options := m.options
	if options.Go == "" {
		options.Go = old.Go
	}
	options, err = selectedOptions(options)
	if err != nil {
		return status, err
	}
	options.Environment, err = m.capture(ctx, options.Go, options.Environment)
	if err != nil {
		return status, err
	}
	options.Environment = artifactStoreEnvironment(options.Environment, old.Environment, options.DisableArtifactStore)
	candidate, err := m.qualify(ctx, options)
	if err != nil {
		return status, err
	}
	if err := m.stage(ctx, candidate, options); err != nil {
		return status, err
	}
	if candidate == old.Active && options.Go == old.Go && slices.Equal(options.Environment, old.Environment) {
		return m.status(ctx, old), nil
	}
	if len(old.Versions) >= 32 && !slices.Contains(old.Versions, candidate) {
		return status, errors.New("32 immutable versions retained; uninstall preserves registry and allows a clean reinstall")
	}
	next := old
	next.Versions = slices.Clone(old.Versions)
	if !slices.Contains(next.Versions, candidate) {
		next.Versions = append(next.Versions, candidate)
	}
	previous := old.Active
	next.Previous, next.Active = &previous, candidate
	next.PreviousGo, next.PreviousEnvironment = old.Go, slices.Clone(old.Environment)
	next.Go, next.Environment = options.Go, options.Environment
	if err := m.verifyInstalled(ctx, next); err != nil {
		return status, err
	}
	if err := m.activate(ctx, old, next); err != nil {
		return m.status(ctx, old), err
	}
	return m.status(ctx, next), nil
}

func (m *Manager) Rollback(parent context.Context) (status Status, err error) {
	ctx, cancel := context.WithTimeout(parent, 2*operationTimeout)
	defer cancel()
	lock, err := m.lock()
	if err != nil {
		return status, err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	if journal, journalErr := m.readJournal(); journalErr == nil {
		if err := m.recoverActivation(ctx, journal); err != nil {
			return status, err
		}
		return m.status(ctx, journal.Before), nil
	} else if !errors.Is(journalErr, os.ErrNotExist) {
		return status, journalErr
	}
	old, err := m.load()
	if err != nil {
		return status, err
	}
	if old.Previous == nil {
		return status, errors.New("no previous installed version is retained")
	}
	next := old
	previous := old.Active
	next.Active, next.Previous = *old.Previous, &previous
	if old.PreviousGo != "" {
		next.Go, next.Environment = old.PreviousGo, slices.Clone(old.PreviousEnvironment)
		next.PreviousGo, next.PreviousEnvironment = old.Go, slices.Clone(old.Environment)
	}
	if err := m.verifyInstalled(ctx, next); err != nil {
		return status, err
	}
	if err := m.activate(ctx, old, next); err != nil {
		return m.status(ctx, old), err
	}
	return m.status(ctx, next), nil
}

func (m *Manager) activate(ctx context.Context, old, next installation) error {
	journal := activation{Before: old, After: next}
	if err := m.writeJournal(journal); err != nil {
		return err
	}
	if err := m.stop(ctx, old); err != nil {
		return errors.Join(err, m.clearJournal())
	}
	if err := m.writeDefinition(next); err != nil {
		return err
	}
	if err := m.save(next); err != nil {
		return errors.Join(err, m.writeDefinition(old))
	}
	activationErr := m.register(ctx, next, true)
	if activationErr == nil {
		activationErr = m.start(ctx, next)
	}
	if activationErr == nil {
		return m.clearJournal()
	}
	// Cleanup must survive the failed/cancelled activation with a finite budget.
	recoverCtx, cancel := context.WithTimeout(context.Background(), operationTimeout)
	defer cancel()
	if err := m.recoverActivation(recoverCtx, journal); err != nil {
		return errors.Join(activationErr, err)
	}
	return fmt.Errorf("activation failed; previous version restored: %w", activationErr)
}

// Uninstall removes only byte-verified service definitions. Immutable binaries
// remain for explicit rollback/recovery, including a currently executing Windows
// launcher. User registry/configuration are retained unless purge is requested.
func (m *Manager) Uninstall(parent context.Context, purge bool) (status Status, err error) {
	ctx, cancel := context.WithTimeout(parent, operationTimeout)
	defer cancel()
	lock, err := m.lock()
	if err != nil {
		return status, err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	state, err := m.load()
	if errors.Is(err, os.ErrNotExist) {
		return Status{SchemaVersion: schemaVersion}, nil
	}
	if err != nil {
		return status, err
	}
	if err := m.stop(ctx, state); err != nil {
		return status, err
	}
	if err := m.unregister(ctx, state); err != nil {
		return status, err
	}
	if err := m.removeDefinition(state); err != nil {
		return status, err
	}
	if purge {
		if err := purgeRegistry(state.ConfigDir); err != nil {
			return status, err
		}
	}
	// #nosec G703 -- Removes only the locked, validated installation manifest.
	if err := os.Remove(filepath.Join(m.options.InstallDir, stateName)); err != nil {
		return status, err
	}
	if runtime.GOOS == "linux" {
		if _, err := m.runner(ctx, "systemctl", "--user", "daemon-reload"); err != nil {
			return status, err
		}
	}
	return Status{SchemaVersion: schemaVersion, Platform: state.Platform, ConfigDir: state.ConfigDir, Recovery: "Service removed; verified immutable binaries remain in the installation directory for explicit removal."}, nil
}

func purgeRegistry(path string) (err error) {
	lock, err := localipc.Lock(path, "registry.lock")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	registry := filepath.Join(path, "registry.json")
	if err := checkFile(registry); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	// #nosec G703 -- Explicit purge deletes only the private registry file, never
	// arbitrary files, project data, the configuration directory or its lock inode.
	return os.Remove(registry)
}

// Run is the common foreground implementation used by all native supervisors.
// It passes a captured environment directly to workspace/backend resolution;
// a GUI login cannot silently select another interactive-shell Go launcher.
func (m *Manager) Run(ctx context.Context, diagnostics io.Writer) (err error) {
	runLock, err := localipc.Lock(m.options.InstallDir, "run.lock")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, runLock.Close()) }()
	stopped, err := m.stopRequested()
	if err != nil {
		return err
	}
	if stopped {
		return nil
	}
	state, err := m.load()
	if err != nil {
		return err
	}
	if err := m.verifySnapshot(ctx, state.Active); err != nil {
		return err
	}
	if err := m.checkDefinition(state); err != nil {
		return err
	}
	current, err := os.Executable()
	if err != nil {
		return err
	}
	digest, err := digestFile(ctx, current)
	if err != nil {
		return err
	}
	if digest != state.Active.DaemonSHA256 {
		return errors.New("service definition launched an obsolete executable; use daemon rollback to recover interrupted activation")
	}
	if _, err := probeExecutable(ctx, state.Go, append(slices.Clone(state.Environment), "GOTOOLCHAIN=local", "GOENV=off"), "version"); err != nil {
		return fmt.Errorf("configured Go launcher is unavailable: %w", err)
	}
	config := service.Config{RuntimeDir: state.RuntimeDir, ConfigDir: state.ConfigDir, Go: state.Go, InstanceID: state.Label, Environment: slices.Clone(state.Environment), Limits: manager.DefaultOptions(), Logger: slog.New(slog.NewJSONHandler(diagnostics, nil))}
	if state.Active.embedded() {
		if state.Active.sharePackages() {
			config.Limits = manager.SharedOptions()
		}
		return service.RunEmbedded(ctx, config, state.Active.sharePackages())
	}
	return service.Run(ctx, config, supervisor.Options{RuntimeDir: state.RuntimeDir, Executable: m.binary(state.Active, "gopls"), Manifest: m.binary(state.Active, "backend.json"), MaxBackends: 4})
}
