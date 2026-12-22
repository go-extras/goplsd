package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/dashboard"
	"github.com/go-extras/goplsd/internal/service"
)

// maxDashboardProjects is the largest page that the status operation returns.
const maxDashboardProjects = 1000

func runDashboard(ctx context.Context, opt options, stdout, stderr io.Writer) (resultErr error) {
	var page redirectPage
	defer func() { resultErr = errors.Join(resultErr, page.remove()) }()
	return dashboard.Run(ctx, dashboard.Options{
		Read:         func(ctx context.Context) (json.RawMessage, error) { return readStatus(ctx, opt.runtimeDir) },
		IncludePaths: opt.includePaths,
		Timing:       dashboard.DefaultTiming(),
		// The deferred call reports a file that cannot be removed.
		Opened: func() { _ = page.remove() }, //nolint:errcheck // see above
		Ready: func(link string) error {
			if _, err := fmt.Fprintf(stdout, "%s\n\nThe link works once. Press Ctrl+C to stop, or close the page: the command ends after 5 minutes without one.\n", link); err != nil {
				return err
			}
			if !opt.open {
				return nil
			}
			path, err := page.create(link)
			if err == nil && path != "" {
				err = openBrowser(ctx, path)
			}
			if err != nil {
				_, err = fmt.Fprintf(stderr, "goplsd: the browser could not be opened (%v); open the link yourself\n", err)
			}
			return err
		},
	})
}

func readStatus(ctx context.Context, runtimeDir string) (json.RawMessage, error) {
	// Dialing prepares a missing runtime directory. A view must not create it.
	if _, err := os.Lstat(runtimeDir); err != nil {
		return nil, err
	}
	reply, err := control(ctx, runtimeDir, service.Request{Version: service.ProtocolVersion, Operation: "status", Limit: maxDashboardProjects})
	if err != nil {
		return nil, err
	}
	if reply.Error != nil {
		return nil, contract.NewError(reply.Error.Code, reply.Error.Identity, nil)
	}
	return reply.Result, nil
}

// redirectPage is a private file that sends the browser to the link. It keeps
// the code out of the browser's command line, which other users of this
// computer can read.
type redirectPage struct {
	mu   sync.Mutex
	dir  string
	used bool
}

// create returns an empty path when the link has been used already.
func (p *redirectPage) create(link string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.used {
		return "", nil
	}
	dir, err := os.MkdirTemp("", "goplsd-dashboard-")
	if err != nil {
		return "", err
	}
	p.dir = dir
	path := filepath.Join(dir, "open.html")
	page := `<!doctype html><meta charset="utf-8"><meta name="referrer" content="no-referrer"><meta http-equiv="refresh" content="0;url=` + html.EscapeString(link) + `"><title>goplsd</title><p>Opening goplsd.`
	return path, os.WriteFile(path, []byte(page), 0o600)
}

func (p *redirectPage) remove() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.used = true
	if p.dir == "" {
		return nil
	}
	err := os.RemoveAll(p.dir)
	if err == nil {
		p.dir = ""
	}
	return err
}

func openBrowser(ctx context.Context, path string) error {
	name, args := "xdg-open", []string{path}
	switch runtime.GOOS {
	case "darwin":
		name = "/usr/bin/open"
	case "windows":
		name, args = "rundll32", []string{"url.dll,FileProtocolHandler", path}
	}
	// #nosec G204 -- a fixed launcher opens a file that this process wrote.
	command := exec.CommandContext(ctx, name, args...)
	if err := command.Start(); err != nil {
		return err
	}
	// xdg-open can stay until the browser closes, so nothing waits for it.
	go func() { _ = command.Wait() }() //nolint:errcheck // the printed link remains if it fails
	return nil
}
