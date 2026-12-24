package cli

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/mcprelay"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/service"
	"github.com/go-extras/goplsd/internal/workspace"
)

// Only the local launcher can request module downloads. Resolve the selection
// before reading stdin. The daemon then sees a normal --root attachment or a
// broker-only session. It never registers a path from roots/list. On a resilient
// connection of this launcher, a tool call can register one, see
// bridge.EnrollingRouter.
//
// found, if set, receives the root before its dependencies are prepared.
func autoProject(ctx context.Context, opt options, selection *bridge.Selection, stderr io.Writer, found func(string) error) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	projects, err := launchProjects(ctx, opt.runtimeDir)
	if err != nil {
		return err
	}
	root, err := projects.launchRoot(ctx, selection.CWD, home)
	if err != nil {
		return err
	}
	if selection.Multi {
		projects = projects.withCheckout(ctx, opt.runtimeDir, selection.CWD, root, stderr)
	}
	if root == "" {
		if selection.Multi {
			hint := "use goplsd_contexts or select a module explicitly"
			if selection.Resilient {
				hint = "the go_* tools need an absolute path or dir, and goplsd_contexts lists the projects"
			}
			_, err := fmt.Fprintln(stderr, "goplsd: no unambiguous Go project here;", hint)
			return err
		}
		return errors.New("no unambiguous Go project here; start in a module directory or use --multi")
	}
	resolved, err := projects.registerRoot(ctx, opt.runtimeDir, root)
	if err != nil {
		return err
	}
	if resolved.root == "" {
		// Inconclusive ownership must not create a new registration that
		// can shadow a linked checkout's private profile on the next launch.
		if selection.Multi {
			_, err := fmt.Fprintln(stderr, "goplsd: cannot confirm Git worktree ownership; check project discovery or select a registered context")
			return err
		}
		return errors.New("cannot confirm Git worktree ownership; check project discovery")
	}
	selection.Root = resolved.root
	if opt.preparePublic {
		if !resolved.allowPreparation() {
			_, err := fmt.Fprintln(stderr, "goplsd: using the project offline; check discovery and prepare custom profiles separately")
			return err
		}
		if found != nil {
			if err := found(resolved.root); err != nil {
				return err
			}
		}
		prepare, cancel := context.WithTimeout(ctx, time.Minute)
		err := preparePublic(prepare, resolved.root, opt.goPath)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// A missing indirect or test-only dependency need not prevent
			// loading the selected packages. The ordinary offline check is
			// authoritative. Keep the selection even when it fails, so a
			// resilient connection can report and retry it.
			_, err = fmt.Fprintf(stderr, "goplsd: %v; trying the selected workspace offline\n", err)
			return err
		}
	}
	return nil
}

// attachResilient keeps the client connected across restarts of the service.
// With an automatic project it connects the client first and selects the
// project next. Clients give a server 10 to 30 seconds to start. Git discovery,
// module downloads and the first load of a large project can take longer.
func attachResilient(ctx context.Context, opt options, request service.Request, stdin io.Reader, stdout, stderr io.Writer) error {
	return mcprelay.Run(ctx, stdin, stdout, func(ctx context.Context) (mcprelay.Link, error) {
		request := request
		if opt.autoProject {
			request.Lookup = rand.Text()
		}
		conn, reader, reply, err := send(ctx, opt.runtimeDir, request)
		if errors.Is(err, errUnsupportedResponse) {
			err = errors.Join(mcprelay.ErrPermanent, err)
		}
		if err != nil {
			return mcprelay.Link{}, err
		}
		if reply.Error != nil {
			err = fmt.Errorf("%s: %s", reply.Error.Code, reply.Error.Message)
			if reply.Error.Code == contract.CodeInvalidConfiguration {
				err = errors.Join(mcprelay.ErrPermanent, err)
			}
		} else {
			err = conn.SetDeadline(time.Time{})
		}
		if err != nil {
			return mcprelay.Link{}, errors.Join(err, closeSocket(conn))
		}
		link := mcprelay.Link{Conn: conn, Reader: reader}
		if opt.autoProject {
			link.Companion = func(ctx context.Context) { selectProject(ctx, opt, request, stderr) }
		}
		return link, nil
	})
}

// selectProject finds the project of a connection that waits for it.
func selectProject(ctx context.Context, opt options, request service.Request, stderr io.Writer) {
	selection := request.Selection
	answer := func(preparing, failed bool) error {
		reply, err := control(ctx, opt.runtimeDir, service.Request{Version: service.ProtocolVersion, Operation: "mcp.select",
			Lookup: request.Lookup, Selection: selection, Preparing: preparing, Failed: failed})
		if err != nil {
			return err
		}
		if reply.Error != nil {
			return fmt.Errorf("select the project: %s: %s", reply.Error.Code, reply.Error.Message)
		}
		return nil
	}
	err := autoProject(ctx, opt, &selection, stderr, func(root string) error {
		selection.Root = root
		return answer(true, false)
	})
	if ctx.Err() != nil {
		return // the connection has ended
	}
	if err != nil {
		// The status tool points to this message.
		err = errors.Join(err, answer(false, true))
	} else {
		err = answer(false, false)
	}
	if err != nil && ctx.Err() == nil {
		fail(stderr, err, exitFailure)
	}
}

// launchRoot never leaves the current checkout. Workspace files take
// precedence over the nearest module. A checkout root without either marker
// may contain a single module further down.
func (projects launchRegistry) launchRoot(ctx context.Context, cwd, home string) (string, error) {
	start, err := project.CanonicalPath(cwd)
	if err != nil {
		return "", err
	}
	boundary, err := project.CanonicalPath(home)
	if err != nil {
		return "", err
	}
	var nearest string
	for dir := start; dir != boundary && dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		marker, err := launchMarker(dir)
		if err != nil {
			return "", err
		}
		if marker == "go.work" {
			return projects.workspaceRoot(ctx, dir, nearest)
		}
		if nearest == "" && marker == "go.mod" {
			nearest = dir
		}
		_, err = os.Lstat(filepath.Join(dir, ".git"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if nearest == "" && start == dir {
			child, err := onlyModule(ctx, dir)
			if err != nil || child == "" {
				return "", err
			}
			marker, err := launchMarker(child)
			if err != nil || marker != "go.work" {
				return child, err
			}
			return projects.workspaceRoot(ctx, child, "")
		}
		break
	}
	return nearest, nil
}

// A module profile with GOWORK=off overrides an enclosing workspace. The
// service applies the most specific registration even for a nested root.
func (projects launchRegistry) workspaceRoot(ctx context.Context, dir, nearest string) (string, error) {
	if nearest == "" {
		info, err := os.Lstat(filepath.Join(dir, "go.mod"))
		if errors.Is(err, os.ErrNotExist) {
			return dir, nil
		}
		if err != nil {
			return "", err
		}
		if !info.Mode().IsRegular() {
			return "", errors.New("automatic selection requires a regular go.mod")
		}
		nearest = dir
	}
	target, err := projects.registeredRoot(ctx, nearest)
	if err != nil {
		return "", err
	}
	if target.profile.GOWORK == "off" {
		return nearest, nil
	}
	// A workspace may intentionally leave out the launch module, even if
	// go.mod and go.work are in the same directory.
	if !workspaceUses(ctx, filepath.Join(dir, "go.work"), nearest) {
		return "", ctx.Err()
	}
	return dir, nil
}

func launchMarker(dir string) (string, error) {
	for _, name := range []string{"go.work", "go.mod"} {
		info, err := os.Lstat(filepath.Join(dir, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("automatic selection requires a regular %s", name)
		}
		return name, nil
	}
	return "", nil
}

// onlyModule returns the module or workspace below the root of a checkout that
// has neither itself. Deeper ones, such as examples, do not compete with it.
func onlyModule(ctx context.Context, checkout string) (string, error) {
	modules, complete := workspace.Modules(ctx, checkout)
	if !complete || len(modules) == 0 {
		return "", ctx.Err()
	}
	depth := func(dir string) int { return strings.Count(dir, string(filepath.Separator)) }
	if len(modules) > 1 && depth(modules[1]) == depth(modules[0]) {
		return "", nil
	}
	return modules[0], nil
}

type launchTarget struct {
	root      string
	profile   project.Profile
	uncertain bool
}

// Project list redacts environment values. Do not guess whether a public
// download would respect a custom privacy rule or fill the right cache.
func (t launchTarget) allowPreparation() bool {
	if t.uncertain {
		return false
	}
	for key := range t.profile.Env {
		switch key {
		case "GOENV", "GOPATH", "GOMODCACHE", "GOPRIVATE", "GONOPROXY", "GONOSUMDB", "GOPROXY", "GOSUMDB", "GOWORK":
			return false
		}
	}
	return t.profile.GOWORK == "" || t.profile.GOWORK == filepath.Join(t.root, "go.work")
}

func (projects launchRegistry) registerRoot(ctx context.Context, runtimeDir, root string) (launchTarget, error) {
	selected, err := projects.registeredRoot(ctx, root)
	if err != nil || selected.root != "" || (selected.uncertain && mayBeLinked(root)) {
		return selected, err
	}
	// An automatic registration covers just this physical tree. It grants no
	// extra edit roots or discovery of other checkouts of the repository.
	cfg := project.Config{Root: root, Discovery: "none"}
	r, err := control(ctx, runtimeDir, service.Request{Version: service.ProtocolVersion, Operation: "project.add", Config: &cfg, Automatic: true})
	if err != nil {
		return launchTarget{}, err
	}
	if r.Error == nil {
		selected.root = root
		return selected, nil
	}
	// Another client may have saved custom settings between list and add.
	// Never update a conflicting registration.
	if r.Conflict != nil {
		current, err := launchProjects(ctx, runtimeDir)
		if err != nil {
			return launchTarget{}, err
		}
		selected, err = current.registeredRoot(ctx, root)
		if err != nil || selected.root != "" {
			return selected, err
		}
	}
	return launchTarget{}, fmt.Errorf("register Go project: %s: %s", r.Error.Code, r.Error.Message)
}

// withCheckout registers the checkout of the launch directory if it has modules
// beside the root of the session. The session can ask about them with dir, and
// its edits can cover the checkout as if the root had a module. A failure only
// takes this away, so it does not end the launch.
func (projects launchRegistry) withCheckout(ctx context.Context, runtimeDir, cwd, root string, stderr io.Writer) launchRegistry {
	added, err := projects.addCheckout(ctx, runtimeDir, cwd, root)
	if err != nil {
		if ctx.Err() == nil {
			fail(stderr, fmt.Errorf("other modules of the checkout are not available: %w", err), exitFailure)
		}
		return projects
	}
	return added
}

// hasOtherModules reports whether a checkout can have modules outside the root
// of the session. A search that ended early does not rule them out.
func hasOtherModules(root string, modules []string, complete bool) bool {
	return !complete || slices.ContainsFunc(modules, func(module string) bool { return root == "" || !workspace.Contains(root, module) })
}

func (projects launchRegistry) addCheckout(ctx context.Context, runtimeDir, cwd, root string) (launchRegistry, error) {
	start, err := project.CanonicalPath(cwd)
	if err != nil {
		return nil, err
	}
	checkout := workspace.CheckoutOf(start)
	if checkout == "" || checkout == root {
		return projects, nil // The registration of the root covers all modules below it.
	}
	if modules, complete := workspace.Modules(ctx, checkout); !hasOtherModules(root, modules, complete) {
		return projects, nil
	}
	owned, err := projects.registeredRoot(ctx, checkout)
	if err != nil || owned.root != "" || owned.uncertain {
		return projects, err
	}
	cfg := project.Config{Root: checkout, Discovery: "none"}
	r, err := control(ctx, runtimeDir, service.Request{Version: service.ProtocolVersion, Operation: "project.add", Config: &cfg, Automatic: true})
	if err != nil {
		return nil, err
	}
	if r.Error != nil && r.Conflict == nil {
		return nil, fmt.Errorf("register the checkout: %s: %s", r.Error.Code, r.Error.Message)
	}
	return launchProjects(ctx, runtimeDir)
}

// A linked Git checkout has a .git file. When the main checkout is
// unreachable, keep standalone directories usable without claiming a
// linked checkout as a new project.
func mayBeLinked(root string) bool {
	for dir := root; ; dir = filepath.Dir(dir) {
		info, err := os.Lstat(filepath.Join(dir, ".git"))
		if !errors.Is(err, os.ErrNotExist) {
			return err != nil || !info.IsDir()
		}
		if dir == filepath.Dir(dir) {
			return false
		}
	}
}

type launchRegistry []project.Project

func launchProjects(ctx context.Context, runtimeDir string) (launchRegistry, error) {
	r, err := control(ctx, runtimeDir, service.Request{Version: service.ProtocolVersion, Operation: "project.list"})
	if err != nil {
		return nil, err
	}
	if r.Error != nil {
		return nil, fmt.Errorf("list Go projects: %s: %s", r.Error.Code, r.Error.Message)
	}
	var projects launchRegistry
	if err := json.Unmarshal(r.Result, &projects); err != nil {
		return nil, err
	}
	return projects, nil
}

func (projects launchRegistry) registeredRoot(ctx context.Context, root string) (launchTarget, error) {
	// Match the service's longest containing checkout rule, including linked
	// worktrees of an existing Git registration. Never attach at the main
	// checkout just because the selected directory is one of its worktrees.
	resolver := workspace.NewResolver("", os.Environ())
	var owner string
	var ambiguous bool
	var selected launchTarget
	for _, p := range projects {
		if p.Discovery == "none" && !workspace.Contains(p.ResolvedRoot, root) {
			continue
		}
		if p.Discovery == "git" && !p.Available && mayBeLinked(root) {
			selected.uncertain = true
		}
		matches, err := resolver.DiscoverContaining(ctx, p, root)
		if err != nil {
			if workspace.Contains(p.ResolvedRoot, root) || ctx.Err() != nil {
				return launchTarget{}, err
			}
			// A linked checkout can be outside the registered root. A
			// failed discovery cannot establish that it has no owner.
			selected.uncertain = true
			continue
		}
		for _, m := range matches {
			if m.Root == owner {
				ambiguous = true
			}
			if len(m.Root) > len(owner) {
				owner = m.Root
				ambiguous = false
				selected.profile = p.Profiles[p.DefaultProfile]
			}
		}
	}
	if ambiguous {
		return launchTarget{}, errors.New("ambiguous checkout ownership; select an explicit context")
	}
	if owner == "" {
		return selected, nil
	}
	if owner != root && filepath.IsAbs(selected.profile.GOWORK) && workspaceUses(ctx, selected.profile.GOWORK, root) {
		root = owner
	}
	selected.root = root
	return selected, nil
}
