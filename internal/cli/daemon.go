package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"

	"github.com/go-extras/goplsd/internal/service"
	"github.com/go-extras/goplsd/internal/userdaemon"
)

const daemonUsage = `Usage: goplsd daemon <operation> [flags]

Operations:
  install     Verify and stage an optional per-user service (does not start it)
  start       Start the installed service and await authenticated readiness
  stop        Drain and stop the installed service
  status      Report installed, loaded and ready as separate states
  doctor      Inspect service ownership, selected versions and Go launcher
  update      Stage verified immutable binaries, drain, activate, recover on failure
  rollback    Activate the retained previous immutable version
  uninstall   Remove the owned service; retain projects unless --purge is explicit
  run         Run the installed foreground service (used by the OS supervisor)
  launch      Run an installed version as a child process (used by launchd)

Flags:
  --install-dir PATH       Private installation state and immutable versions
  --service-dir PATH       User service-definition directory
  --runtime-dir PATH       Private broker/backend runtime directory
  --config-dir PATH        Persistent project registry directory
  --executable PATH        Explicit goplsd binary (default: current executable)
  --backend PATH           Qualified private gopls binary (install/update)
  --backend-manifest PATH  Matching backend manifest (install/update)
  --engine                 Use the embedded engine (default on install/update)
  --share-packages=false   Disable sharing between worktrees (install/update)
  --go PATH                Explicit Go launcher (resolved and captured at install)
  --no-artifact-store      Disable persistent artifacts (install/update)
  --login                  Enable optional login startup during installation
  --purge                  Delete only the project registry during uninstall
  --json                   Machine-readable service state

No operation installs a system-wide service, enables Linux lingering, or
changes shell startup files. Use goplsd serve when no user manager is available.
`

func runDaemon(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "--help" || args[0] == "help" {
		return write(stdout, stderr, daemonUsage)
	}
	operation := args[0]
	// Installers probe the selected binary, which can differ from this CLI.
	// Handle the probe without resolving paths or starting a user service.
	if operation == "run" && len(args) == 2 && args[1] == "--check-engine-install" {
		return exitOK
	}
	if operation == "launch" {
		// The rest is a command, not flags of goplsd.
		code, err := userdaemon.Launch(ctx, args[1:], stdout, stderr)
		if err != nil {
			return fail(stderr, err, exitFailure)
		}
		return code
	}
	switch operation {
	case "install", "start", "stop", "status", "doctor", "update", "rollback", "uninstall", "run":
	default:
		return fail(stderr, fmt.Errorf("unknown daemon operation %q", operation), exitUsage)
	}
	var options userdaemon.Options
	var purge, asJSON, noArtifactStore bool
	flags := flag.NewFlagSet("daemon "+operation, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&options.InstallDir, "install-dir", "", "private installation directory")
	flags.StringVar(&options.ServiceDir, "service-dir", "", "user service definition directory")
	flags.StringVar(&options.RuntimeDir, "runtime-dir", "", "private runtime directory")
	flags.StringVar(&options.ConfigDir, "config-dir", "", "project registry directory")
	flags.StringVar(&options.Executable, "executable", "", "explicit goplsd binary")
	flags.StringVar(&options.Backend, "backend", "", "qualified private backend")
	flags.StringVar(&options.Manifest, "backend-manifest", "", "matching backend manifest")
	flags.BoolVar(&options.Engine, "engine", false, "use the embedded engine")
	flags.BoolVar(&options.SharePackages, "share-packages", false, "share analysis between worktrees with --engine")
	flags.StringVar(&options.Go, "go", "", "Go launcher")
	flags.BoolVar(&options.Login, "login", false, "start at user login")
	flags.BoolVar(&noArtifactStore, "no-artifact-store", false, "disable persistent semantic artifacts")
	flags.BoolVar(&purge, "purge", false, "explicitly delete the project registry")
	flags.BoolVar(&asJSON, "json", false, "JSON output")
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return write(stdout, stderr, daemonUsage)
		}
		return fail(stderr, err, exitUsage)
	}
	if flags.NArg() != 0 || purge && operation != "uninstall" || options.Login && operation != "install" {
		return fail(stderr, errors.New("unexpected arguments; --login is for install and --purge is for uninstall"), exitUsage)
	}
	set := explicitFlags(flags)
	if set["no-artifact-store"] {
		options.DisableArtifactStore = &noArtifactStore
	}
	if options.DisableArtifactStore != nil && operation != "install" && operation != "update" {
		return fail(stderr, errors.New("--no-artifact-store requires daemon install or update"), exitUsage)
	}
	if (set["engine"] || set["share-packages"]) && operation != "install" && operation != "update" {
		return fail(stderr, errors.New("--engine and --share-packages require daemon install or update"), exitUsage)
	}
	if operation == "install" || operation == "update" {
		var err error
		options.Engine, options.SharePackages, err = engineMode(set, options.Engine, options.SharePackages, options.Backend, options.Manifest)
		if err != nil {
			return fail(stderr, err, exitUsage)
		}
	}
	for _, value := range []*string{&options.InstallDir, &options.ServiceDir, &options.RuntimeDir, &options.ConfigDir, &options.Executable, &options.Backend, &options.Manifest} {
		if *value != "" {
			absolute, err := filepath.Abs(*value)
			if err != nil {
				return fail(stderr, err, exitUsage)
			}
			*value = absolute
		}
	}
	manager, err := userdaemon.New(options)
	if err != nil {
		return fail(stderr, err, exitUsage)
	}
	if operation == "run" {
		if err := manager.Run(ctx, stderr); err != nil {
			return fail(stderr, err, exitFailure)
		}
		return exitOK
	}
	var state userdaemon.Status
	switch operation {
	case "install":
		state, err = manager.Install(ctx)
	case "start":
		state, err = manager.Start(ctx)
	case "stop":
		state, err = manager.Stop(ctx)
	case "status", "doctor":
		state, err = manager.Status(ctx)
	case "update":
		state, err = manager.Update(ctx)
	case "rollback":
		state, err = manager.Rollback(ctx)
	case "uninstall":
		state, err = manager.Uninstall(ctx, purge)
	}
	if err != nil {
		return fail(stderr, err, exitFailure)
	}
	if state.Ready {
		state.Access = serviceAccess(ctx, state.RuntimeDir)
	}
	if asJSON {
		if err := json.NewEncoder(stdout).Encode(state); err != nil {
			return fail(stderr, err, exitFailure)
		}
	} else {
		data, err := json.MarshalIndent(state, "", "  ")
		if err != nil {
			return fail(stderr, err, exitFailure)
		}
		if code := write(stdout, stderr, string(data)+"\n"); code != exitOK {
			return code
		}
	}
	if state.Access != "" {
		// The user is at the terminal now, and an agent cannot do this later.
		if code := write(stderr, stderr, "goplsd: "+state.Access+"\n"); code != exitOK {
			return code
		}
	}
	if operation == "doctor" && (state.Recovery != "" || state.ManagerError != "" || state.Access != "") {
		return exitFailure
	}
	return exitOK
}

// serviceAccess asks the service, because macOS decides for each program. The
// terminal can have access to a cache that the service does not have.
func serviceAccess(ctx context.Context, runtimeDir string) string {
	reply, err := control(ctx, runtimeDir, service.Request{Version: service.ProtocolVersion, Operation: "access"})
	if err != nil || reply.Error == nil {
		return ""
	}
	// An earlier version does not know the operation and returns another error.
	reason, action, blocked := reply.Error.BlockedAccess()
	if !blocked {
		return ""
	}
	return reason + ". Please " + action + "."
}
