package service

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/editor"
	"github.com/go-extras/goplsd/internal/keeper"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/supervisor"
	"github.com/go-extras/goplsd/internal/watch"
)

// Run owns the entire foreground service lifetime. OS service installation is
// separate; an installed supervisor can run this same command without a shell.
func Run(ctx context.Context, config Config, options supervisor.Options) (err error) {
	options.IdleTTL = config.Limits.IdleTTL
	options.MaxSessionsPerShard = config.Limits.MaxSessionsPerShard
	pool, err := supervisor.New(options)
	if err != nil {
		return err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		err = errors.Join(err, pool.Close(closeCtx))
	}()
	config.BackendIdentity = pool.Identity()
	if config.ArtifactStore != "" {
		// openErr must not shadow the named result, which the deferred close
		// below joins its error into.
		persister, closeStore, unavailable, openErr := openPersister(ctx, config.ArtifactStore, config.Logger)
		if openErr != nil {
			return openErr
		}
		config.artifactStoreUnavailable = unavailable
		if persister != nil {
			// Deferred before the service closes, so it runs after the last
			// build has stopped using the persister.
			defer func() { err = errors.Join(err, closeStore()) }()
			config.persister = persister
		}
	}
	s, err := New(config, &poolFactory{pool: pool})
	if err != nil {
		return err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		err = errors.Join(err, s.Close(closeCtx))
	}()
	s.editors, err = editor.New(pool, config.Limits, s.config.Logger)
	if err != nil {
		return err
	}
	s.backendStatus = func() any { return pool.Status() }
	s.backendIdentity = pool.Identity
	s.upgrade = func(ctx context.Context, executable, manifest string) (err error) {
		// Qualification failure must leave the live backend and its leases intact.
		candidate, err := pool.PrepareUpgrade(ctx, executable, manifest)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, candidate.Close()) }()
		resume, err := s.pauseAdmission(ctx)
		if err != nil {
			return err
		}
		defer resume()
		s.mu.Lock()
		shards := map[string]bool{}
		for _, record := range s.contexts {
			shards[record.Context.Profile.ShardKey] = true
		}
		s.mu.Unlock()
		for _, status := range s.manager.Status().Contexts {
			shards[status.ShardKey] = true
		}
		for shard := range shards {
			if err := s.editors.CloseShard(ctx, shard); err != nil {
				return err
			}
			if err := s.manager.Drain(ctx, shard, "backend_upgrade"); err != nil {
				return err
			}
		}
		if err := pool.ApplyUpgrade(ctx, candidate); err != nil {
			return err
		}
		var result error
		for _, status := range s.manager.Status().Contexts {
			result = errors.Join(result, s.manager.Remove(ctx, status.ContextID), s.manager.Remove(ctx, indexedKey(status.ContextID)))
		}
		return result
	}
	return s.Serve(ctx)
}

type poolFactory struct{ pool *supervisor.Pool }

func (f *poolFactory) Open(ctx context.Context, spec manager.Spec, generation uint64, subscriptions *watch.Set) (manager.Session, error) {
	session, err := f.pool.Open(ctx, supervisor.SessionSpec{Identity: contract.Identity{ContextID: spec.ContextID, Generation: generation}, ShardKey: spec.ShardKey, Root: spec.Root, Roots: []string{spec.Root}, ReadRoots: spec.ReadRoots, ModuleRoots: spec.ModuleRoots, Environment: spec.Environment, LaunchEnvironment: spec.LaunchEnvironment, GoExecutable: spec.GoExecutable, Settings: spec.Configuration, Watcher: subscriptions})
	if err != nil {
		return nil, err
	}
	return newPoolSession(session), nil
}
func (f *poolFactory) DrainShard(ctx context.Context, key string) error {
	return f.pool.DrainShard(ctx, key)
}
func (f *poolFactory) TryDrainIdleShard(ctx context.Context, key string) (bool, error) {
	return f.pool.TryDrainIdleShard(ctx, key)
}

type poolSession struct {
	*supervisor.Session
	mu       sync.Mutex
	identity contract.Identity
}

func newPoolSession(session *supervisor.Session) *poolSession {
	return &poolSession{Session: session, identity: session.Identity()}
}

func (s *poolSession) Identity() contract.Identity {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.identity
}

func (s *poolSession) Connect(ctx context.Context) (manager.Client, error) { return s.OpenMCP(ctx) }
func (s *poolSession) NotifyChanges(ctx context.Context, events []watch.Event) error {
	converted := make([]keeper.FileEvent, len(events))
	for i, event := range events {
		converted[i] = keeper.FileEvent{URI: event.URI, Type: event.Type}
	}
	return s.Session.NotifyChanges(ctx, converted)
}

func (s *poolSession) ReconcileSnapshot(ctx context.Context, generation uint64, _, _ watch.Snapshot, inspect func(context.Context, manager.SnapshotLookup), validate func(context.Context) error) error {
	previous := s.Identity()
	if inspect != nil || generation <= previous.Generation {
		return contract.NewError(contract.CodeStaleGeneration, previous, nil)
	}
	if err := s.FenceChanges(ctx); err != nil {
		return contract.NewError(contract.CodeBackendFailure, previous, err)
	}
	if err := validate(ctx); err != nil {
		return err
	}
	select {
	case <-s.Done():
		return contract.NewError(contract.CodeBackendFailure, previous, s.Err())
	default:
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.identity != previous {
		return contract.NewError(contract.CodeStaleGeneration, previous, nil)
	}
	s.identity.Generation = generation
	return nil
}
