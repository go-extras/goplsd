package service

import (
	"context"
	"encoding/hex"
	"errors"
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
	s, err := New(config, &poolFactory{pool: pool})
	if err != nil {
		return err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		err = errors.Join(err, s.Close(closeCtx))
	}()
	s.editors, err = editor.New(pool, config.Limits)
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
	return &poolSession{Session: session}, nil
}
func (f *poolFactory) DrainShard(ctx context.Context, key string) error {
	return f.pool.DrainShard(ctx, key)
}
func (f *poolFactory) TryDrainIdleShard(ctx context.Context, key string) (bool, error) {
	return f.pool.TryDrainIdleShard(ctx, key)
}

type poolSession struct{ *supervisor.Session }

func (s *poolSession) Connect(ctx context.Context) (manager.Client, error) { return s.OpenMCP(ctx) }
func (s *poolSession) NotifyChanges(ctx context.Context, events []watch.Event) error {
	converted := make([]keeper.FileEvent, len(events))
	for i, event := range events {
		converted[i] = keeper.FileEvent{URI: event.URI, Type: event.Type}
	}
	return s.Session.NotifyChanges(ctx, converted)
}

func (s *poolSession) AcknowledgeSourceChanges(ctx context.Context, events []watch.Event,
	previous, next watch.Snapshot,
) (bool, error) {
	converted := make([]supervisor.DiskSourceChange, len(events))
	for i, event := range events {
		path, err := watch.URIPath(event.URI)
		if err != nil {
			return false, err
		}
		old, new := previous.Entries[path], next.Entries[path]
		converted[i] = supervisor.DiskSourceChange{URI: event.URI, Before: hex.EncodeToString(old.Digest[:]), After: hex.EncodeToString(new.Digest[:])}
	}
	return s.Session.AcknowledgeSourceChanges(ctx, converted)
}
