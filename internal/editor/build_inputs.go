package editor

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/watch"
)

// buildInputUpstream is implemented by the embedded engine. Each installed
// environment owns an independent Go build cache for this editor.
type buildInputUpstream interface {
	BuildEnvironment() []string
	BuildInputsCurrent(context.Context, watch.Snapshot, watch.Snapshot) (bool, error)
	RenewBuildInputs(ctx context.Context) error
	BuildInputsApplied() error
}

type editorBuildInputs struct {
	upstream     buildInputUpstream
	clientConfig bool
	// The session mutex guards the published revision and pending change.
	revision      uint64
	pending       bool
	previousViews map[string]struct{} // semantic lane
}

// prepareBuildInputs lets the broker refresh the core's environment with
// workspace/configuration. For editors without that capability the broker
// answers those callbacks with the editor settings it already validated.
func (s *session) prepareBuildInputs(message *envelope) error {
	upstream, ok := s.upstream.(buildInputUpstream)
	if !ok {
		return nil
	}
	if len(upstream.BuildEnvironment()) == 0 {
		return nil
	}
	var params map[string]json.RawMessage
	if err := json.Unmarshal(message.Params, &params); err != nil {
		return err
	}
	capabilities := make(map[string]json.RawMessage)
	if raw := params["capabilities"]; len(raw) != 0 {
		if err := json.Unmarshal(raw, &capabilities); err != nil {
			return err
		}
	}
	workspace := make(map[string]json.RawMessage)
	if raw := capabilities["workspace"]; len(raw) != 0 {
		if err := json.Unmarshal(raw, &workspace); err != nil {
			return err
		}
	}
	s.buildInputs = &editorBuildInputs{upstream: upstream, clientConfig: string(workspace["configuration"]) == "true", revision: 1}
	if workspace == nil {
		workspace = make(map[string]json.RawMessage)
	}
	workspace["configuration"] = json.RawMessage("true")
	raw, err := json.Marshal(workspace)
	if err != nil {
		return err
	}
	if capabilities == nil {
		capabilities = make(map[string]json.RawMessage)
	}
	capabilities["workspace"] = raw
	params["capabilities"], err = json.Marshal(capabilities)
	if err != nil {
		return err
	}
	settings, err := s.settings(s.clientSettings)
	if err != nil {
		return err
	}
	params["initializationOptions"], err = json.Marshal(settings)
	if err != nil {
		return err
	}
	message.Params, err = json.Marshal(params)
	return err
}

func (s *session) applyBuildEnvironment(environment map[string]string) {
	if s.buildInputs == nil {
		return
	}
	items := s.buildInputs.upstream.BuildEnvironment()
	for _, item := range items {
		if key, value, ok := strings.Cut(item, "="); ok {
			environment[key] = value
		}
	}
}

func (s *session) respondBuildConfiguration(message envelope) (bool, error) {
	if s.buildInputs == nil || s.buildInputs.clientConfig || message.Method != "workspace/configuration" {
		return false, nil
	}
	var params struct {
		Items []struct {
			Section string `json:"section"`
		} `json:"items"`
	}
	if err := json.Unmarshal(message.Params, &params); err != nil {
		return true, err
	}
	if len(params.Items) > 256 {
		return true, s.failure(contract.CodeResourceExhausted, nil)
	}
	s.mu.Lock()
	settings := s.clientSettings
	s.mu.Unlock()
	merged, err := s.settings(settings)
	if err != nil {
		return true, err
	}
	result := make([]map[string]any, len(params.Items))
	for i, item := range params.Items {
		if item.Section == "" || item.Section == "gopls" {
			result[i] = merged
		}
	}
	raw, err := marshalFrame(map[string]any{"jsonrpc": "2.0", "id": message.ID, "result": result})
	if err != nil {
		return true, err
	}
	return true, s.writeUp(s.ctx, raw)
}

// refreshBuildInputs runs in the semantic lane. Changing the environment
// rebuilds the core's views while leaving its open documents in the session.
func (s *session) refreshBuildInputs(ctx context.Context, before, after watch.Snapshot) error {
	b := s.buildInputs
	if b == nil {
		return nil
	}
	if b.previousViews == nil {
		current, err := b.upstream.BuildInputsCurrent(ctx, before, after)
		if err != nil {
			return s.failure(contract.CodeNotReady, err)
		}
		if current {
			return nil
		}
		views, err := s.buildViews(ctx)
		if err != nil {
			return s.failure(contract.CodeNotReady, err)
		}
		s.mu.Lock()
		b.revision++
		b.pending = true
		s.replaceDeliveryLocked()
		s.mu.Unlock()
		if err := b.upstream.RenewBuildInputs(ctx); err != nil {
			s.mu.Lock()
			b.pending = false
			s.mu.Unlock()
			return s.failure(contract.CodeNotReady, err)
		}
		b.previousViews = views
	}
	if err := s.notify(ctx, "workspace/didChangeConfiguration", map[string]any{"settings": map[string]any{}}); err != nil {
		return s.failure(contract.CodeNotReady, err)
	}
	// The core handles the notification before this command, but doesn't
	// report configuration failures as a response. Require it to retire all
	// the views that used the old environment before publishing the revision.
	views, err := s.buildViews(ctx)
	if err != nil {
		return s.failure(contract.CodeNotReady, err)
	}
	if len(views) == 0 {
		return s.failure(contract.CodeNotReady, nil)
	}
	for id := range views {
		if _, old := b.previousViews[id]; old {
			return s.failure(contract.CodeNotReady, nil)
		}
	}
	if err := b.upstream.BuildInputsApplied(); err != nil {
		return s.failure(contract.CodeNotReady, err)
	}
	b.previousViews = nil
	s.mu.Lock()
	b.pending = false
	s.info.DiskSequence++
	s.mu.Unlock()
	return nil
}

func (s *session) buildViews(ctx context.Context) (map[string]struct{}, error) {
	response, err := s.call(ctx, "workspace/executeCommand", map[string]any{"command": "gopls.views"})
	if err != nil {
		return nil, err
	}
	var views []struct{ ID string }
	if err := json.Unmarshal(response.Result, &views); err != nil {
		return nil, err
	}
	ids := make(map[string]struct{}, len(views))
	for _, view := range views {
		if view.ID == "" {
			return nil, s.failure(contract.CodeNotReady, nil)
		}
		ids[view.ID] = struct{}{}
	}
	return ids, nil
}

func (s *session) buildRevision() (uint64, bool) {
	if s.buildInputs == nil {
		return 0, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buildInputs.revision, !s.buildInputs.pending
}

func (s *session) checkBuildReply(ctx context.Context, revision uint64) error {
	if revision == 0 {
		return nil
	}
	if current, ready := s.buildRevision(); !ready || current != revision {
		return s.failure(contract.CodeNotReady, nil)
	}
	current, err := s.buildInputs.upstream.BuildInputsCurrent(ctx, watch.Snapshot{}, watch.Snapshot{})
	if actual, ready := s.buildRevision(); err != nil || !current || !ready || actual != revision {
		return s.failure(contract.CodeNotReady, err)
	}
	return nil
}
