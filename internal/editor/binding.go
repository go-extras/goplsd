package editor

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/editguard"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/watch"
)

// Binding owns one native MCP connection attached to one immutable editor
// handle. It is never rebound to an editor that reused a native numeric ID.
type Binding struct {
	session    *session
	clientID   string
	ctx        context.Context
	cancel     context.CancelFunc
	mu         sync.Mutex
	native     manager.Client
	released   bool
	pending    int
	deliveries int
	once       sync.Once
	releaseErr error
}

type bindingCall struct {
	session *session
	release func()
	locked  bool
}

func (c *bindingCall) finish() {
	if c == nil {
		return
	}
	if c.locked {
		c.session.unlock()
		c.locked = false
	}
	if c.release != nil {
		c.release()
		c.release = nil
	}
}

// observe releases the semantic lane while filesystem I/O runs, then
// reacquires it before the caller validates the result against current editor
// and disk sequences. Any intervening mutation makes that validation fail.
func (c *bindingCall) observe(ctx context.Context, previous watch.Snapshot) (watch.Snapshot, error) {
	c.session.unlock()
	c.locked = false
	snapshot, err := c.session.observeInputs(ctx, previous, requestRefresh)
	if err != nil {
		return watch.Snapshot{}, err
	}
	if err = c.session.lock(ctx); err != nil {
		return watch.Snapshot{}, err
	}
	c.locked = true
	return snapshot, nil
}

func (s *session) attach(ctx context.Context, client string) (*Binding, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if client == "" || len(client) > 256 {
		return nil, s.failure(contract.CodeInvalidConfiguration, nil)
	}
	s.mu.Lock()
	if s.ctx.Err() != nil || s.info.State != "ready" {
		identity := s.info.Identity
		s.mu.Unlock()
		return nil, fail(contract.CodeStaleGeneration, identity, nil)
	}
	if len(s.bindings) >= s.registry.limits.MaxPending {
		identity := s.info.Identity
		s.mu.Unlock()
		return nil, fail(contract.CodeOverloaded, identity, nil)
	}
	lifetime, cancel := context.WithCancel(s.ctx)
	binding := &Binding{session: s, clientID: client, ctx: lifetime, cancel: cancel}
	s.bindings[binding] = struct{}{}
	s.mu.Unlock()
	return binding, nil
}
func (b *Binding) Release() error {
	b.once.Do(func() {
		b.cancel()
		b.mu.Lock()
		b.released = true
		if b.native != nil {
			b.releaseErr = b.native.Close()
			b.native = nil
		}
		b.mu.Unlock()
		b.session.mu.Lock()
		delete(b.session.bindings, b)
		b.session.mu.Unlock()
	})
	return b.releaseErr
}
func (s *session) closeBindings() error {
	s.mu.Lock()
	bindings := make([]*Binding, 0, len(s.bindings))
	for b := range s.bindings {
		bindings = append(bindings, b)
	}
	s.mu.Unlock()
	var err error
	for _, b := range bindings {
		err = errors.Join(err, b.Release())
	}
	return err
}
func (b *Binding) connection(ctx context.Context) (manager.Client, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.released || b.ctx.Err() != nil {
		return nil, b.session.failure(contract.CodeStaleGeneration, nil)
	}
	if b.native == nil {
		native, err := b.session.upstream.OpenMCP(ctx)
		if err != nil {
			return nil, err
		}
		b.native = native
	}
	return b.native, nil
}
func (b *Binding) begin(parent context.Context, bytes int64, minSequence uint64) (context.Context, manager.Client, manager.Metadata, watch.Snapshot, *bindingCall, error) {
	s := b.session
	ctx, cancel := context.WithTimeout(parent, s.registry.limits.RequestTimeout)
	stop := context.AfterFunc(b.ctx, cancel)
	cleanup := func() { stop(); cancel() }
	b.mu.Lock()
	if b.released || b.ctx.Err() != nil {
		// The editor disconnected or its session ended: the handle expired,
		// and retrying it cannot succeed.
		b.mu.Unlock()
		cleanup()
		return nil, nil, manager.Metadata{}, watch.Snapshot{}, nil, s.failure(contract.CodeStaleGeneration, nil)
	}
	if b.pending >= s.registry.limits.MaxPendingPerClient {
		b.mu.Unlock()
		cleanup()
		return nil, nil, manager.Metadata{}, watch.Snapshot{}, nil, s.failure(contract.CodeOverloaded, nil)
	}
	b.pending++
	b.mu.Unlock()
	s.mu.Lock()
	if s.pendingCalls >= s.registry.limits.MaxPending || bytes > s.registry.limits.MaxQueuedBytes-s.callBytes {
		s.mu.Unlock()
		b.mu.Lock()
		b.pending--
		b.mu.Unlock()
		cleanup()
		return nil, nil, manager.Metadata{}, watch.Snapshot{}, nil, s.failure(contract.CodeOverloaded, nil)
	}
	s.pendingCalls++
	s.callBytes += bytes
	s.mu.Unlock()
	release := func() {
		s.mu.Lock()
		s.pendingCalls--
		s.used = time.Now()
		s.callBytes -= bytes
		s.mu.Unlock()
		b.mu.Lock()
		b.pending--
		b.mu.Unlock()
		cleanup()
	}
	var observation refreshObservation
	for attempt := 0; ; attempt++ {
		var err error
		observation, err = s.observeRefresh(ctx, requestRefresh)
		if err != nil {
			release()
			return nil, nil, manager.Metadata{}, watch.Snapshot{}, nil, err
		}
		if err = s.lock(ctx); err != nil {
			release()
			return nil, nil, manager.Metadata{}, watch.Snapshot{}, nil, err
		}
		if err = s.commitRefresh(ctx, observation); err == nil {
			break
		}
		s.unlock()
		var failure *contract.Error
		if attempt != 0 || !errors.As(err, &failure) || failure.Data().Code != contract.CodeNotReady || ctx.Err() != nil {
			release()
			return nil, nil, manager.Metadata{}, watch.Snapshot{}, nil, err
		}
	}
	call := &bindingCall{session: s, release: release, locked: true}
	metadata := s.metadata(b.clientID)
	if metadata.Sequence < minSequence {
		call.finish()
		return nil, nil, manager.Metadata{}, watch.Snapshot{}, nil, s.failure(contract.CodeNotReady, nil)
	}
	native, err := b.connection(ctx)
	if err != nil {
		call.finish()
		return nil, nil, manager.Metadata{}, watch.Snapshot{}, nil, err
	}
	return ctx, native, metadata, observation.snapshot, call, nil
}
func (b *Binding) accept(ctx context.Context, call *bindingCall, metadata manager.Metadata, previous watch.Snapshot, result any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	if len(raw) > b.session.registry.limits.MaxResultBytes {
		return b.session.failure(contract.CodeResourceExhausted, nil)
	}
	snapshot, err := call.observe(ctx, previous)
	if err != nil {
		return err
	}
	if snapshot.Revision != metadata.Revision || !metadataEqual(metadata, b.session.metadata(b.clientID)) {
		return b.session.failure(contract.CodeNotReady, nil)
	}
	if b.session.buildInputs != nil {
		revision, _ := b.session.buildRevision()
		if err := b.session.checkBuildReply(ctx, revision); err != nil {
			return err
		}
	}
	select {
	case <-b.ctx.Done():
		return b.session.failure(contract.CodeStaleGeneration, nil)
	case <-b.session.upstream.Done():
		return b.session.failure(contract.CodeStaleGeneration, nil)
	default:
	}
	return nil
}
func (b *Binding) InitializeResult(parent context.Context) (*mcp.InitializeResult, manager.Metadata, error) {
	ctx, native, metadata, snapshot, call, err := b.begin(parent, 0, 0)
	if err != nil {
		return nil, metadata, err
	}
	defer call.finish()
	result := native.InitializeResult()
	if err := b.accept(ctx, call, metadata, snapshot, result); err != nil {
		return nil, metadata, err
	}
	return result, metadata, nil
}
func (b *Binding) ListTools(parent context.Context, params *mcp.ListToolsParams, minSequence uint64) (*mcp.ListToolsResult, manager.Metadata, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, manager.Metadata{}, err
	}
	ctx, native, metadata, snapshot, call, err := b.begin(parent, int64(len(raw)), minSequence)
	if err != nil {
		return nil, metadata, err
	}
	defer call.finish()
	result, err := native.ListTools(ctx, params)
	if check := b.accept(ctx, call, metadata, snapshot, result); check != nil {
		return nil, metadata, check
	}
	return result, metadata, err
}
func (b *Binding) CallTool(parent context.Context, params *mcp.CallToolParams, minSequence uint64) (*mcp.CallToolResult, manager.Metadata, error) {
	if params == nil {
		return nil, manager.Metadata{}, b.session.failure(contract.CodeInvalidConfiguration, nil)
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, manager.Metadata{}, err
	}
	ctx, native, metadata, snapshot, call, err := b.begin(parent, int64(len(raw)), minSequence)
	if err != nil {
		return nil, metadata, err
	}
	defer call.finish()
	s := b.session
	s.mu.Lock()
	inventory := s.inventory
	documents := cloneDocuments(s.documents)
	s.mu.Unlock()
	policy := s.policy(inventory, b.clientID)
	arguments, err := editguard.PrepareEditorArguments(policy, params.Name, params.Arguments, func(path string) string {
		if runtime.GOOS == "windows" {
			return path
		}
		if doc, ok := documents[watch.PathURI(path)]; ok {
			if nativePath, err := watch.URIPath(doc.URI); err == nil {
				return nativePath
			}
		}
		return s.editorPath(path)
	})
	if err != nil {
		return nil, metadata, err
	}
	prepared := *params
	prepared.Arguments = arguments
	result, err := native.CallTool(ctx, &prepared)
	if err == nil {
		proposal, validation := editguard.ValidateNativeDocuments(ctx, policy, params.Name, result, documents)
		if validation != nil {
			return nil, metadata, validation
		}
		metadata.Proposal = proposal
	}
	if check := b.accept(ctx, call, metadata, snapshot, result); check != nil {
		return nil, metadata, check
	}
	return result, metadata, err
}
func (b *Binding) PinDelivery(parent context.Context, metadata manager.Metadata) (context.Context, func(), error) {
	if !metadataEqual(metadata, b.session.metadata(b.clientID)) {
		return nil, nil, b.session.failure(contract.CodeStaleGeneration, nil)
	}
	b.mu.Lock()
	if b.released || b.ctx.Err() != nil {
		b.mu.Unlock()
		return nil, nil, b.session.failure(contract.CodeStaleGeneration, nil)
	}
	if b.deliveries >= b.session.registry.limits.MaxPendingPerClient {
		b.mu.Unlock()
		return nil, nil, b.session.failure(contract.CodeOverloaded, nil)
	}
	b.deliveries++
	b.mu.Unlock()
	s := b.session
	s.mu.Lock()
	epoch := s.deliveryEpoch
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(parent, s.registry.limits.RequestTimeout)
	stopEpoch := context.AfterFunc(epoch, cancel)
	stopClient := context.AfterFunc(b.ctx, cancel)
	var once sync.Once
	release := func() {
		once.Do(func() {
			stopEpoch()
			stopClient()
			cancel()
			b.mu.Lock()
			b.deliveries--
			b.mu.Unlock()
		})
	}
	if ctx.Err() != nil || b.ctx.Err() != nil || !metadataEqual(metadata, s.metadata(b.clientID)) {
		release()
		return nil, nil, s.failure(contract.CodeStaleGeneration, nil)
	}
	return ctx, release, nil
}
