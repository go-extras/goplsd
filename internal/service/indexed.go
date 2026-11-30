package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"unicode"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/semanticindex"
	"github.com/go-extras/goplsd/internal/watch"
	"github.com/go-extras/goplsd/internal/workspace"
)

const indexedPrefix = "index-"

func indexedKey(contextID string) string { return indexedPrefix + contextID }
func isIndexedShard(key string) bool     { return strings.HasPrefix(key, indexedPrefix) }

func indexedSpec(resolved workspace.Context, spec manager.Spec) (manager.Spec, error) {
	profile := resolved.Profile
	if profile.GOOS != "linux" || profile.GOARCH != "amd64" || profile.CGO != "0" ||
		profile.GOWORK != "off" || profile.ModuleMode != "readonly" || resolved.WorkspaceFile != "" ||
		len(resolved.Modules) != 1 || resolved.Modules[0].Directory != resolved.Root ||
		len(profile.Settings) != 0 || len(resolved.ExcludedRoots) != 0 {
		return manager.Spec{}, failure(contract.CodeIndexProfile, nil)
	}
	for _, input := range profile.Environment {
		key, value, _ := strings.Cut(input, "=")
		switch key {
		case "GOFLAGS":
			if value != "" && value != "-mod=readonly" {
				return manager.Spec{}, failure(contract.CodeIndexProfile, nil)
			}
		case "GOEXPERIMENT", "GOPACKAGESDRIVER":
			if value != "" && (key != "GOPACKAGESDRIVER" || value != "off") {
				return manager.Spec{}, failure(contract.CodeIndexProfile, nil)
			}
		case "GOAMD64":
			if value != "" && value != "v1" {
				return manager.Spec{}, failure(contract.CodeIndexProfile, nil)
			}
		}
	}
	var tags []string
	for _, flag := range profile.BuildFlags {
		if flag == "-mod=readonly" {
			continue
		}
		value, ok := strings.CutPrefix(flag, "-tags=")
		if !ok {
			return manager.Spec{}, failure(contract.CodeIndexProfile, nil)
		}
		tags = append(tags, strings.FieldsFunc(value, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })...)
	}
	spec.Key = indexedKey(spec.Key)
	spec.ShardKey = indexedPrefix + spec.ProfileKey
	spec.Indexed, spec.IndexTags = true, tags
	return spec, nil
}

type indexGroup struct {
	engine *semanticindex.Engine
	epoch  uint64
	users  int
}

// The manager owns all indexed leases. Groups keep only engines with an
// opening or live session, and use the same active-context budget as gopls.
type indexPool struct {
	mu       sync.Mutex
	groups   map[string]*indexGroup
	epoch    uint64
	maxBytes int64
	maxFiles int
}

func newIndexPool(maxFiles int, maxBytes int64) *indexPool {
	return &indexPool{groups: make(map[string]*indexGroup), maxFiles: maxFiles, maxBytes: maxBytes}
}

func (p *indexPool) acquire(spec manager.Spec) *indexGroup {
	p.mu.Lock()
	defer p.mu.Unlock()
	group := p.groups[spec.ShardKey]
	if group == nil {
		p.epoch++
		group = &indexGroup{epoch: p.epoch, engine: semanticindex.New(semanticindex.Config{
			GoExecutable: spec.GoExecutable, BuildKey: spec.ProfileKey,
			Environment: append(append([]string{}, spec.Environment...), "GOFLAGS=-mod=readonly", "GOPACKAGESDRIVER=off"),
			Reuse:       true, Layout: "postings", MaxInputBytes: p.maxBytes, MaxInputFiles: p.maxFiles,
		})}
		p.groups[spec.ShardKey] = group
	}
	group.users++
	return group
}

func (p *indexPool) release(shard string, group *indexGroup) {
	p.mu.Lock()
	defer p.mu.Unlock()
	group.users--
	if group.users == 0 {
		delete(p.groups, shard)
	}
}

func (p *indexPool) open(ctx context.Context, spec manager.Spec, generation uint64) (manager.Session, error) {
	group := p.acquire(spec)
	identity := contract.Identity{ContextID: spec.ContextID, BackendEpoch: group.epoch, Generation: generation}
	checkout := fmt.Sprintf("%s/%d", spec.Key, generation)
	publication, err := group.engine.Attach(ctx, checkout, spec.Root, spec.IndexTags)
	if err != nil {
		p.release(spec.ShardKey, group)
		code := contract.CodeWorkspaceLoadFailed
		switch {
		case errors.Is(err, semanticindex.ErrInputBudget):
			code = contract.CodeResourceExhausted
		case errors.Is(err, semanticindex.ErrInputsChanged):
			code = contract.CodeNotReady
		default:
			if typed, ok := errors.AsType[*contract.Error](err); ok {
				code = typed.Data().Code
			}
		}
		return nil, failure(code, err)
	}
	return &indexedSession{pool: p, group: group, shard: spec.ShardKey, root: spec.Root,
		identity: identity, checkout: publication.Checkout, generation: publication.Generation,
		done: make(chan struct{}), closing: make(chan struct{}, 1)}, nil
}

type indexedSession struct {
	pool       *indexPool
	group      *indexGroup
	shard      string
	root       string
	identity   contract.Identity
	checkout   string
	generation uint64
	done       chan struct{}
	closing    chan struct{}
}

func (s *indexedSession) Identity() contract.Identity { return s.identity }
func (s *indexedSession) Done() <-chan struct{}       { return s.done }
func (s *indexedSession) Err() error                  { return nil }

func (s *indexedSession) available(ctx context.Context) error {
	select {
	case <-s.done:
		return contract.NewError(contract.CodeStaleGeneration, s.identity, nil)
	default:
		return ctx.Err()
	}
}

func (s *indexedSession) SnapshotCurrent(ctx context.Context) (bool, error) {
	if err := s.available(ctx); err != nil {
		return false, err
	}
	current, err := s.group.engine.Current(ctx, s.checkout, s.generation)
	if typed, ok := errors.AsType[*contract.Error](err); ok && typed.Data().Code == contract.CodeUnavailableRoot {
		return false, nil // The manager may rebuild against the new graph.
	}
	return current, err
}

func (s *indexedSession) Barrier(ctx context.Context) error {
	current, err := s.SnapshotCurrent(ctx)
	if err == nil && !current {
		err = contract.NewError(contract.CodeNotReady, s.identity, nil)
	}
	return err
}

func (s *indexedSession) NotifyChanges(ctx context.Context, _ []watch.Event) error {
	return s.available(ctx)
}

func (s *indexedSession) Connect(ctx context.Context) (manager.Client, error) {
	if err := s.available(ctx); err != nil {
		return nil, err
	}
	return &indexedClient{session: s}, nil
}

func (s *indexedSession) Close(ctx context.Context) error {
	select {
	case <-s.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case s.closing <- struct{}{}:
	}
	defer func() { <-s.closing }()
	select {
	case <-s.done:
		return nil
	default:
	}
	if err := s.group.engine.Release(ctx, s.checkout, s.generation); err != nil {
		return err
	}
	p := s.pool
	p.release(s.shard, s.group)
	close(s.done)
	return nil
}
