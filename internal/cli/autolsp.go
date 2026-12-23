package cli

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/lsprouter"
	"github.com/go-extras/goplsd/internal/service"
	"github.com/go-extras/goplsd/internal/workspace"
)

// runAutoLSP serves a language client that edits files in several checkouts.
func runAutoLSP(ctx context.Context, opt options, request service.Request, stdin io.Reader, stdout io.Writer) error {
	host := &editorHost{runtimeDir: opt.runtimeDir, cwd: request.Selection.CWD, request: request}
	return lsprouter.New(host, host.cwd).Run(ctx, stdin, stdout)
}

type editorHost struct {
	runtimeDir string
	cwd        string
	request    service.Request
}

var (
	errNoModule = errors.New("the file is not in a Go module or workspace")
	errForeign  = errors.New("the project is not registered and does not belong to the repository of this session. Register it with goplsd project add --root")
	errLinked   = errors.New("goplsd cannot confirm which registered repository owns this Git worktree. Check goplsd project list")
)

// Locate finds the project of a directory. It registers a missing project
// only for the repository in which the client was started. The path comes from
// a document of the client, and an agent can be talked into editing a file
// anywhere.
func (h *editorHost) Locate(ctx context.Context, dir string) (string, error) {
	root, err := h.locate(ctx, dir)
	return root, unavailable(err)
}

// unavailable lets the router wait for a service that restarts.
func unavailable(err error) error {
	if errors.Is(err, errNoService) {
		return errors.Join(lsprouter.ErrUnavailable, err)
	}
	return err
}

func (h *editorHost) locate(ctx context.Context, dir string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	projects, err := launchProjects(ctx, h.runtimeDir)
	if err != nil {
		return "", err
	}
	root, err := projects.launchRoot(ctx, dir, home)
	if err != nil {
		return "", err
	}
	if root == "" || !workspace.Contains(root, dir) {
		return "", errNoModule
	}
	owned, err := projects.registeredRoot(ctx, root)
	if err != nil {
		return "", err
	}
	if owned.root != "" {
		return owned.root, nil
	}
	if !h.launchedIn(ctx, projects, root, home) {
		return "", errForeign
	}
	added, err := projects.registerRoot(ctx, h.runtimeDir, root)
	if err != nil {
		return "", err
	}
	if added.root == "" {
		return "", errLinked
	}
	return added.root, nil
}

func (h *editorHost) launchedIn(ctx context.Context, projects launchRegistry, root, home string) bool {
	if own, err := projects.launchRoot(ctx, h.cwd, home); err == nil && own == root {
		return true
	}
	resolver := workspace.NewResolver("", os.Environ())
	own, err := resolver.Repository(ctx, h.cwd)
	if err != nil {
		return false
	}
	other, err := resolver.Repository(ctx, root)
	return err == nil && own == other
}

func (h *editorHost) Open(ctx context.Context, root string) (net.Conn, *bufio.Reader, error) {
	request := h.request
	request.Selection.CWD, request.Selection.Root = root, root
	conn, reader, reply, err := send(ctx, h.runtimeDir, request)
	if err != nil {
		return nil, nil, unavailable(err)
	}
	if reply.Error != nil {
		return nil, nil, errors.Join(contract.NewError(reply.Error.Code, reply.Error.Identity, nil), closeSocket(conn))
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return nil, nil, errors.Join(err, closeSocket(conn))
	}
	return conn, reader, nil
}
