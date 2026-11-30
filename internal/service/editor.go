package service

import (
	"bufio"
	"context"
	"errors"
	"net"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/workspace"
)

// bufferedConnection preserves frames pipelined behind the broker envelope.
// Transport ownership and all deadline operations remain on the original socket.
type bufferedConnection struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConnection) Read(data []byte) (int, error) { return c.reader.Read(data) }

func (s *Service) forwardEditor(ctx context.Context, conn net.Conn, reader *bufio.Reader, request Request) {
	refuse := func(err error) {
		s.respond(conn, Response{Version: ProtocolVersion, Error: failureData(err)})
	}
	selection := request.Selection
	if s.editors == nil {
		refuse(failure(contract.CodeUnsupportedBackend, nil))
		return
	}
	if selection.EditorSession != "" || selection.Multi || selection.Indexed || (selection.Root == "" && selection.ContextID == "") ||
		(selection.ContextID != "" && (selection.Root != "" || selection.Profile != "")) ||
		len(request.ClientName) > 128 || strings.ContainsAny(request.ClientName, "\r\n\x00") {
		refuse(failure(contract.CodeInvalidConfiguration, nil))
		return
	}
	finish, err := s.admitOperation(ctx)
	if err != nil {
		refuse(err)
		return
	}
	defer finish()
	resolved, err := s.resolve(ctx, selection)
	if err != nil {
		refuse(err)
		return
	}
	if resolved == nil {
		refuse(failure(contract.CodeUnavailableRoot, nil))
		return
	}
	key := resolutionScope(*resolved)
	unlock, err := s.lockScope(ctx, key)
	if err != nil {
		refuse(err)
		return
	}
	defer unlock()
	resolved, err = s.resolve(ctx, selection)
	if err != nil || resolved == nil {
		if err == nil {
			err = failure(contract.CodeUnavailableRoot, nil)
		}
		refuse(err)
		return
	}
	if resolutionScope(*resolved) != key {
		refuse(failure(contract.CodeStaleGeneration, nil))
		return
	}
	release, err := s.holdResolution(*resolved)
	if err != nil {
		refuse(err)
		return
	}
	defer release()
	if err := s.retireSuperseded(ctx, *resolved, nil); err != nil {
		refuse(err)
		return
	}
	spec, err := contextSpec(*resolved)
	if err == nil {
		err = s.checkResolution(ctx, *resolved)
	}
	if err != nil {
		refuse(err)
		return
	}
	if !s.respond(conn, Response{Version: ProtocolVersion, Result: map[string]bool{"connected": true}}) {
		return
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return
	}
	// Revalidate after publication: a concurrent registry mutation must either
	// see and close the reservation or make this check refuse the stale spec.
	// The scope gate covers competing attaches only until this handoff.
	forwardCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var validationErr error
	admitted := func() {
		validationErr = s.checkResolution(forwardCtx, *resolved)
		if validationErr != nil {
			cancel()
		}
		unlock()
		finish()
	}
	err = s.editors.Open(forwardCtx, spec, request.ClientName, &bufferedConnection{Conn: conn, reader: reader}, admitted)
	if validationErr != nil {
		err = validationErr
	}
	if err != nil {
		s.config.Logger.Info("editor_closed", "code", failureData(err).Code)
	}
}

func (s *Service) attachEditor(ctx context.Context, selection bridge.Selection, clientID string) (bridge.Binding, error) {
	if selection.Root != "" || selection.ContextID != "" || selection.Profile != "" || selection.Multi || selection.Indexed {
		return nil, failure(contract.CodeInvalidConfiguration, nil)
	}
	if s.editors == nil {
		return nil, failure(contract.CodeUnsupportedBackend, nil)
	}
	info, err := s.editors.Lookup(selection.EditorSession)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	record, found := s.contexts[info.ContextID]
	s.mu.Unlock()
	if !found {
		return nil, failure(contract.CodeUnknownContext, nil)
	}
	if err := s.checkResolution(ctx, record.Context); err != nil {
		return nil, err
	}
	binding, err := s.editors.Attach(ctx, selection.EditorSession, clientID)
	if err != nil {
		return nil, err
	}
	return &checkedEditorBinding{Binding: binding, service: s, resolved: record.Context}, nil
}

type checkedEditorBinding struct {
	bridge.Binding
	service  *Service
	resolved workspace.Context
}

func (b *checkedEditorBinding) InitializeResult(ctx context.Context) (*mcp.InitializeResult, manager.Metadata, error) {
	finish, err := b.service.admitOperation(ctx)
	if err != nil {
		return nil, manager.Metadata{}, err
	}
	defer finish()
	if err := b.service.checkResolution(ctx, b.resolved); err != nil {
		return nil, manager.Metadata{}, err
	}
	return b.Binding.InitializeResult(ctx)
}

func (b *checkedEditorBinding) ListTools(ctx context.Context, params *mcp.ListToolsParams, sequence uint64) (*mcp.ListToolsResult, manager.Metadata, error) {
	finish, err := b.service.admitOperation(ctx)
	if err != nil {
		return nil, manager.Metadata{}, err
	}
	defer finish()
	if err := b.service.checkResolution(ctx, b.resolved); err != nil {
		return nil, manager.Metadata{}, err
	}
	return b.Binding.ListTools(ctx, params, sequence)
}

func (b *checkedEditorBinding) CallTool(ctx context.Context, params *mcp.CallToolParams, sequence uint64) (*mcp.CallToolResult, manager.Metadata, error) {
	finish, err := b.service.admitOperation(ctx)
	if err != nil {
		return nil, manager.Metadata{}, err
	}
	defer finish()
	if err := b.service.checkResolution(ctx, b.resolved); err != nil {
		return nil, manager.Metadata{}, err
	}
	return b.Binding.CallTool(ctx, params, sequence)
}

func (s *Service) closeContext(ctx context.Context, id string) error {
	var editorErr error
	if s.editors != nil {
		editorErr = s.editors.CloseContext(ctx, id)
	}
	return errors.Join(editorErr, s.manager.Remove(ctx, id), s.manager.Remove(ctx, indexedKey(id)))
}

func (s *Service) restartBackend(ctx context.Context, shard string) error {
	resume, err := s.pauseAdmission(ctx)
	if err != nil {
		return err
	}
	defer resume()
	if s.editors != nil {
		if err := s.editors.CloseShard(ctx, shard); err != nil {
			return err
		}
	}
	return s.manager.Drain(ctx, shard, "operator_restart")
}
