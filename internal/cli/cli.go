// Package cli owns command dispatch and process-level output conventions.
package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/localipc"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/service"
	"github.com/go-extras/goplsd/internal/supervisor"
	"github.com/go-extras/goplsd/internal/userdaemon"
	"github.com/go-extras/goplsd/internal/version"
)

const (
	exitOK      = 0
	exitFailure = 1
	exitUsage   = 2
)
const usage = `Usage: goplsd <command> [flags]

Commands:
  serve       Run the private per-user foreground service
  daemon      Install and manage the optional per-user login service
  shutdown    Drain and stop the foreground service
  project     add, list, get, update, remove, refresh registrations
  context     list, close, refresh analysis contexts
  backend     restart or upgrade a qualified backend
  mcp         Attach a standard MCP stdio client
  lsp         Forward one independent editor LSP session over stdio
  editor      list live sessions for explicit agent attachment
  status      Inspect registry, contexts, limits and metrics
  dashboard   Show the same data as a live read-only web page
  doctor      Resolve and diagnose a workspace without activating it
  query       Answer questions about Go code in a shell line
  remind      Name the goplsd call for a shell search in Go files (agent hook)
  support     Export a redacted JSON support bundle
  help        Show this help
  version     Show application and build identity

Common flags: --runtime-dir PATH --json
MCP flags: --root PATH | --context ID | --editor-session HANDLE; --profile NAME; --multi | --indexed | --hybrid
Use mcp --multi --resilient to connect before the project is loaded and to retry a failed load.
Automatic MCP: mcp --auto-project [--multi] [--prepare-public --go PATH]
LSP flags: --auto-project | --root PATH | --context ID; --profile NAME; --client-name NAME
serve uses the embedded gopls core and shares package analysis by default.
--share-packages=false isolates analysis. --backend PATH --backend-manifest PATH
selects the private backend explicitly. --go PATH and --config-dir PATH select
the SDK and registry. --no-artifact-store disables persistent artifacts.
--max-inventory-bytes sets the per-context inventory budget in bytes.
--initialization-timeout sets the cold startup budget (default 2m).
--request-timeout sets the per-request budget (default 30s).
dashboard --open shows the page in the default browser. --include-paths adds
project folders to it. The command stops when no page has been open for 5 minutes.
goplsd <command> --help lists the flags of a command.
Documentation: https://github.com/go-extras/goplsd/tree/master/docs
`

// Run preserves the embedding API for noninteractive CLI tests.
func Run(args []string, stdout, stderr io.Writer, build version.Info) int {
	return RunContext(context.Background(), args, strings.NewReader(""), stdout, stderr, build)
}

type options struct {
	editorSession, clientName                                                                                   string
	runtimeDir, configDir, goPath, backend, manifest, root, contextID, profile, configFile, name, discovery, id string
	artifactStore                                                                                               string
	noArtifactStore, embedded, sharePackages                                                                    bool
	json, multi, indexed, hybrid, includePaths, open                                                            bool
	resilient                                                                                                   bool
	autoProject, preparePublic                                                                                  bool
	revision                                                                                                    uint64
	maxInventoryBytes                                                                                           int64
	offset, limit, maxBackends, maxContexts, maxInitializing, maxPending, maxConcurrent, maxFiles               int
	recentContexts                                                                                              int
	recentTTL                                                                                                   time.Duration
	idleTTL, requestTimeout, initializationTimeout, pollInterval                                                time.Duration
}

func RunContext(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, build version.Info) int {
	if len(args) == 0 {
		return write(stdout, stderr, usage)
	}
	command := args[0]
	if command == "help" || command == "-h" || command == "--help" || command == "version" || command == "--version" {
		if len(args) != 1 {
			return fail(stderr, fmt.Errorf("command %q does not accept arguments", command), exitUsage)
		}
		if command == "version" || command == "--version" {
			return write(stdout, stderr, build.String()+"\n")
		}
		return write(stdout, stderr, usage)
	}
	if command == "daemon" {
		return runDaemon(ctx, args[1:], stdout, stderr)
	}
	if command == "remind" {
		return runRemind(ctx, args[1:], stdin, stdout, stderr)
	}
	if command == "query" {
		return runQuery(ctx, args[1:], stdout, stderr, build)
	}
	operation := command
	remaining := args[1:]
	if command == "project" || command == "context" || command == "backend" || command == "editor" {
		if len(remaining) == 0 {
			return fail(stderr, fmt.Errorf("%s requires a subcommand", command), exitUsage)
		}
		if slices.Contains([]string{"-h", "--help", "help"}, remaining[0]) {
			return write(stdout, stderr, groupHelp(command))
		}
		operation += "." + remaining[0]
		remaining = remaining[1:]
	}
	if _, known := commandHelp[operation]; !known {
		return fail(stderr, fmt.Errorf("unknown command %q; run goplsd --help", operation), exitUsage)
	}
	opt, err := parse(operation, remaining)
	if help, ok := errors.AsType[helpError](err); ok {
		return write(stdout, stderr, string(help))
	}
	if err != nil {
		return fail(stderr, err, exitUsage)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return fail(stderr, err, exitFailure)
	}
	selection := bridge.Selection{ContextID: opt.contextID, Root: opt.root, Profile: opt.profile, CWD: cwd, Multi: opt.multi, Resilient: opt.resilient, Indexed: opt.indexed, Hybrid: opt.hybrid, EditorSession: opt.editorSession}
	if opt.root != "" {
		selection.Root, err = filepath.Abs(opt.root)
		if err != nil {
			return fail(stderr, err, exitUsage)
		}
	}
	if operation == "serve" {
		limits := manager.DefaultOptions()
		limits.MaxContexts = opt.maxContexts
		limits.MaxInitializations = opt.maxInitializing
		limits.MaxPending = opt.maxPending
		limits.MaxConcurrent = opt.maxConcurrent
		limits.MaxFiles = opt.maxFiles
		limits.MaxInventoryBytes = opt.maxInventoryBytes
		limits.IdleTTL = opt.idleTTL
		limits.RecentContexts = opt.recentContexts
		limits.RecentTTL = opt.recentTTL
		limits.RecentHeapBytes = manager.SharedOptions().RecentHeapBytes
		limits.InitializationTimeout = opt.initializationTimeout
		limits.RequestTimeout = opt.requestTimeout
		limits.PollInterval = opt.pollInterval
		goPath, lookupErr := exec.LookPath(opt.goPath)
		if lookupErr != nil {
			return fail(stderr, fmt.Errorf("configured Go SDK launcher is unavailable: %w", lookupErr), exitFailure)
		}
		goPath, lookupErr = filepath.Abs(goPath)
		if lookupErr != nil {
			return fail(stderr, lookupErr, exitFailure)
		}
		environment := os.Environ()
		captured, captureErr := userdaemon.CaptureGoEnvironment(ctx, goPath, environment)
		if captureErr != nil {
			return fail(stderr, captureErr, exitFailure)
		}
		// Workspace resolution still applies its existing environment allowlist
		// and offline policy to foreground-specific build settings.
		config := service.Config{
			RuntimeDir: opt.runtimeDir, ConfigDir: opt.configDir, Go: goPath, Environment: append(environment, captured...),
			Limits: limits, Logger: slog.New(slog.NewJSONHandler(stderr, nil)),
			ArtifactStore: opt.artifactStore, DisableArtifactStore: opt.noArtifactStore,
		}
		if opt.embedded {
			err = service.RunEmbedded(ctx, config, opt.sharePackages)
		} else {
			restore := service.TuneServiceGC()
			defer restore()
			err = service.Run(ctx, config, supervisor.Options{RuntimeDir: opt.runtimeDir, Executable: opt.backend, Manifest: opt.manifest, MaxBackends: opt.maxBackends})
		}
		if err != nil {
			return fail(stderr, err, exitFailure)
		}
		return exitOK
	}
	if operation == "dashboard" {
		if err := runDashboard(ctx, opt, stdout, stderr); err != nil {
			return fail(stderr, err, exitFailure)
		}
		return exitOK
	}
	request := service.Request{Version: service.ProtocolVersion, Operation: operation, Selection: selection, ID: opt.id, Revision: opt.revision, Offset: opt.offset, Limit: opt.limit, IncludePaths: opt.includePaths, Executable: opt.backend, Manifest: opt.manifest, ClientName: opt.clientName}
	if operation == "project.add" || operation == "project.update" {
		config, err := readConfig(opt)
		if err != nil {
			return fail(stderr, err, exitUsage)
		}
		request.Config = &config
	}
	if operation == "lsp" && opt.autoProject {
		if err := runAutoLSP(ctx, opt, request, stdin, stdout); err != nil {
			return fail(stderr, err, exitFailure)
		}
		return exitOK
	}
	if operation == "mcp" || operation == "lsp" {
		if opt.resilient {
			if err := attachResilient(ctx, opt, request, stdin, stdout, stderr); err != nil {
				return fail(stderr, err, exitFailure)
			}
			return exitOK
		}
		if opt.autoProject {
			if err := autoProject(ctx, opt, &request.Selection, stderr, nil); err != nil {
				return fail(stderr, err, exitFailure)
			}
		}
		if err := attach(ctx, opt.runtimeDir, request, stdin, stdout); err != nil {
			return fail(stderr, err, exitFailure)
		}
		return exitOK
	}
	response, err := control(ctx, opt.runtimeDir, request)
	if err != nil {
		if opt.json {
			typed, ok := errors.AsType[*contract.Error](err)
			if !ok {
				typed = contract.NewError(contract.CodeBackendFailure, contract.Identity{}, err)
			}
			data := typed.Data()
			if writeErr := json.NewEncoder(stdout).Encode(service.Response{Version: service.ProtocolVersion, Error: &data}); writeErr != nil {
				return fail(stderr, writeErr, exitFailure)
			}
			return exitFailure
		}
		return fail(stderr, err, exitFailure)
	}
	if opt.json || operation == "support" {
		if err := json.NewEncoder(stdout).Encode(response); err != nil {
			return fail(stderr, err, exitFailure)
		}
	} else {
		if err := human(stdout, response); err != nil {
			return fail(stderr, err, exitFailure)
		}
	}
	if response.Error != nil {
		return exitFailure
	}
	if operation == "doctor" {
		var result struct {
			Healthy bool `json:"healthy"`
		}
		if err := json.Unmarshal(response.Result, &result); err != nil || !result.Healthy {
			return exitFailure
		}
	}
	return exitOK
}

// Explicit flags distinguish a missing path from the default mode. Do not
// select the embedded engine when one half of a backend pair is missing.
func explicitFlags(flags *flag.FlagSet) map[string]bool {
	set := make(map[string]bool)
	flags.Visit(func(f *flag.Flag) { set[f.Name] = true })
	return set
}

func engineMode(set map[string]bool, engine, sharing bool, backend, manifest string) (bool, bool, error) {
	native := set["backend"] || set["backend-manifest"]
	if !set["engine"] {
		engine = !native
	}
	switch {
	case engine && native:
		return false, false, errors.New("embedded engine does not use --backend or --backend-manifest")
	case !engine && sharing:
		return false, false, errors.New("--share-packages requires the embedded engine")
	case !engine && (backend == "" || manifest == ""):
		return false, false, errors.New("private backend mode requires --backend and --backend-manifest")
	}
	return engine, engine && (!set["share-packages"] || sharing), nil
}

func parse(operation string, args []string) (options, error) {
	opt := options{}
	cache, err := os.UserCacheDir()
	if err != nil {
		return opt, err
	}
	config, err := os.UserConfigDir()
	if err != nil {
		return opt, err
	}
	fs := flag.NewFlagSet(operation, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opt.runtimeDir, "runtime-dir", filepath.Join(cache, "goplsd", "run"), "private runtime directory")
	fs.StringVar(&opt.configDir, "config-dir", filepath.Join(config, "goplsd"), "persistent configuration directory")
	fs.StringVar(&opt.goPath, "go", "go", "Go executable")
	fs.StringVar(&opt.backend, "backend", "", "qualified private gopls executable")
	fs.StringVar(&opt.manifest, "backend-manifest", "", "matching private backend manifest")
	fs.BoolVar(&opt.embedded, "engine", false, "serve with the embedded gopls core (default)")
	fs.BoolVar(&opt.sharePackages, "share-packages", false, "share type-checked packages between worktrees (enabled by default in the embedded engine)")
	fs.StringVar(&opt.root, "root", "", "explicit workspace root")
	fs.StringVar(&opt.contextID, "context", "", "explicit context identity")
	fs.StringVar(&opt.editorSession, "editor-session", "", "explicit live editor attachment handle")
	fs.StringVar(&opt.clientName, "client-name", "", "editor display name")
	fs.StringVar(&opt.profile, "profile", "", "registered profile")
	fs.StringVar(&opt.configFile, "config", "", "project configuration JSON file")
	fs.StringVar(&opt.name, "name", "", "project display name")
	fs.StringVar(&opt.discovery, "discovery", "git", "git or none")
	fs.StringVar(&opt.id, "id", "", "project/context/shard identity")
	fs.Uint64Var(&opt.revision, "revision", 0, "expected registration revision")
	fs.BoolVar(&opt.json, "json", false, "versioned JSON output")
	fs.BoolVar(&opt.multi, "multi", false, "enable explicit multi-context broker tools")
	if operation == "mcp" {
		fs.BoolVar(&opt.resilient, "resilient", false, "connect at once, load the project in the background and retry a failed load")
		fs.BoolVar(&opt.autoProject, "auto-project", false, "select and register the launch directory's Go project")
		fs.BoolVar(&opt.preparePublic, "prepare-public", false, "cache missing checksum-pinned public modules before automatic selection")
	}
	if operation == "lsp" {
		fs.BoolVar(&opt.autoProject, "auto-project", false, "select the project of each file and serve several checkouts")
	}
	fs.BoolVar(&opt.indexed, "indexed", false, "select saved-file semantic index tools")
	fs.BoolVar(&opt.hybrid, "hybrid", false, "select saved-file index and native navigation tools")
	fs.BoolVar(&opt.includePaths, "include-paths", false, "include project names and paths in a support export, or project folders in the dashboard")
	if operation == "dashboard" {
		fs.BoolVar(&opt.open, "open", false, "open the page in the default browser")
	}
	fs.IntVar(&opt.offset, "offset", 0, "registry page offset")
	fs.IntVar(&opt.limit, "limit", 100, "registry page size")
	fs.IntVar(&opt.maxBackends, "max-backends", 4, "maximum process shards")
	fs.IntVar(&opt.maxContexts, "max-contexts", 8, "maximum warm keepers")
	fs.IntVar(&opt.maxInitializing, "max-initializing", 2, "maximum simultaneous initializations")
	fs.IntVar(&opt.maxPending, "max-pending", 128, "maximum pending requests")
	fs.IntVar(&opt.maxConcurrent, "max-concurrent", 8, "maximum dispatched requests")
	fs.IntVar(&opt.maxFiles, "max-files", 100000, "maximum inventory files per context")
	if operation == "serve" {
		fs.DurationVar(&opt.initializationTimeout, "initialization-timeout", manager.DefaultOptions().InitializationTimeout, "context and client initialization budget")
		fs.Int64Var(&opt.maxInventoryBytes, "max-inventory-bytes", manager.DefaultOptions().MaxInventoryBytes, "maximum inventory bytes per context")
	}
	fs.DurationVar(&opt.idleTTL, "idle-ttl", 5*time.Minute, "how long a project without a client stays open; if it is set and no --recent flag is, it is for all projects")
	fs.IntVar(&opt.recentContexts, "recent-contexts", 0, "how many projects, those that clients asked last, stay open for --recent-ttl without a client")
	fs.DurationVar(&opt.recentTTL, "recent-ttl", manager.SharedOptions().RecentTTL, "how long the recent projects stay open, unless the memory is short")
	fs.DurationVar(&opt.requestTimeout, "request-timeout", 30*time.Second, "end-to-end request budget")
	fs.DurationVar(&opt.pollInterval, "poll-interval", time.Second, "inventory reconciliation period")
	fs.StringVar(&opt.artifactStore, "experimental-artifact-store", "", "existing private directory for persistent semantic artifacts")
	fs.BoolVar(&opt.noArtifactStore, "no-artifact-store", false, "disable persistent semantic artifacts")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return opt, helpError(flagHelp(operation, fs))
	} else if err != nil {
		return opt, err
	}
	if fs.NArg() != 0 {
		return opt, errors.New("unexpected positional arguments; use --root or --id")
	}
	if operation == "serve" {
		set := explicitFlags(fs)
		opt.embedded, opt.sharePackages, err = engineMode(set, opt.embedded, opt.sharePackages, opt.backend, opt.manifest)
		if err != nil {
			return opt, err
		}
		if opt.sharePackages {
			shared := manager.SharedOptions()
			if !set["max-contexts"] {
				opt.maxContexts = shared.MaxContexts
			}
			if !set["max-initializing"] {
				opt.maxInitializing = min(opt.maxContexts, shared.MaxInitializations)
			}
			if !set["recent-contexts"] && (!set["idle-ttl"] || set["recent-ttl"]) {
				opt.recentContexts = shared.RecentContexts
			}
		}
	}
	if operation == "serve" && opt.initializationTimeout <= 0 {
		return opt, errors.New("--initialization-timeout must be positive")
	}
	if operation == "serve" && (opt.recentContexts < 0 || opt.recentTTL <= 0) {
		return opt, errors.New("--recent-contexts must not be negative, and --recent-ttl must be positive")
	}
	if operation == "serve" && opt.recentContexts == 0 && explicitFlags(fs)["recent-ttl"] {
		return opt, errors.New("--recent-ttl needs --recent-contexts")
	}
	if operation == "serve" && (opt.maxInventoryBytes <= 0 || opt.maxInventoryBytes == math.MaxInt64) {
		return opt, errors.New("--max-inventory-bytes must be positive and below the maximum signed 64-bit integer")
	}
	if opt.resilient && !opt.multi {
		return opt, errors.New("--resilient requires --multi")
	}
	if opt.autoProject && (opt.root != "" || opt.contextID != "" || opt.editorSession != "" || opt.profile != "") {
		return opt, errors.New("--auto-project cannot be combined with --root, --context, --editor-session or --profile")
	}
	if opt.preparePublic && !opt.autoProject {
		return opt, errors.New("--prepare-public requires --auto-project")
	}
	if opt.contextID != "" && (opt.root != "" || opt.profile != "") {
		return opt, errors.New("--context cannot be combined with --root or --profile")
	}
	if opt.editorSession != "" && (operation != "mcp" || opt.contextID != "" || opt.root != "" || opt.profile != "" || opt.multi || opt.indexed || opt.hybrid) {
		return opt, errors.New("--editor-session is exclusive to single-session MCP and cannot be combined with --root, --context, --profile, --multi, --indexed or --hybrid")
	}
	if opt.hybrid && (operation != "mcp" || opt.indexed || opt.multi) {
		return opt, errors.New("--hybrid requires single-context MCP and cannot be combined with --indexed or --multi")
	}
	if opt.indexed && (operation != "mcp" || opt.multi) {
		return opt, errors.New("--indexed requires single-context MCP")
	}
	if operation == "lsp" && (opt.multi || (opt.root == "" && opt.contextID == "" && !opt.autoProject)) {
		return opt, errors.New("lsp requires --auto-project or one explicit --root or --context")
	}
	if opt.clientName != "" && (operation != "lsp" || len(opt.clientName) > 128 || strings.ContainsAny(opt.clientName, "\r\n\x00")) {
		return opt, errors.New("--client-name requires lsp and a single-line name of at most 128 bytes")
	}
	if opt.artifactStore != "" && operation != "serve" {
		return opt, errors.New("--experimental-artifact-store requires serve")
	}
	if opt.noArtifactStore && operation != "serve" {
		return opt, errors.New("--no-artifact-store requires serve")
	}
	if opt.noArtifactStore && opt.artifactStore != "" {
		return opt, errors.New("--no-artifact-store cannot be combined with --experimental-artifact-store")
	}
	for _, value := range []*string{&opt.runtimeDir, &opt.configDir, &opt.backend, &opt.manifest, &opt.root, &opt.artifactStore} {
		if *value != "" {
			absolute, err := filepath.Abs(*value)
			if err != nil {
				return opt, err
			}
			*value = absolute
		}
	}
	return opt, nil
}

func readConfig(opt options) (project.Config, error) {
	if opt.configFile == "" {
		if opt.root == "" {
			return project.Config{}, errors.New("project add/update requires --root or --config")
		}
		return project.Config{Name: opt.name, Root: opt.root, Discovery: opt.discovery}, nil
	}
	// #nosec G304 G703 -- The user explicitly selected a bounded configuration file, never an executable.
	file, err := os.Open(opt.configFile)
	if err != nil {
		return project.Config{}, err
	}
	data, readErr := io.ReadAll(io.LimitReader(file, bridge.MaxFrame+1))
	err = errors.Join(readErr, file.Close())
	if err != nil {
		return project.Config{}, err
	}
	if len(data) > bridge.MaxFrame {
		return project.Config{}, errors.New("configuration exceeds size limit")
	}
	var config project.Config
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil {
		return project.Config{}, err
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return project.Config{}, errors.New("configuration has trailing JSON")
	}
	return config, nil
}

type response struct {
	Version  int               `json:"version"`
	Result   json.RawMessage   `json:"result,omitempty"`
	Error    *contract.Failure `json:"error,omitempty"`
	Choices  []bridge.Choice   `json:"choices,omitempty"`
	Conflict *project.Conflict `json:"conflict,omitempty"`
}

var (
	errUnsupportedResponse = errors.New("unsupported management response")
	// errNoService marks a failed connection to the service. It may be
	// starting again.
	errNoService = errors.New("the service cannot be reached")
)

func noService(err error) error {
	return contract.NewError(contract.CodeBackendFailure, contract.Identity{}, errors.Join(errNoService, err))
}

func send(ctx context.Context, runtimeDir string, request service.Request) (connection net.Conn, buffer *bufio.Reader, reply response, resultErr error) {
	conn, err := service.Dial(ctx, runtimeDir)
	if err != nil {
		// Waiting for the service does not repair the owner or the mode of its
		// directory. The socket itself changes during a start.
		if refused := localipc.Verify(filepath.Clean(runtimeDir)); refused != nil && !errors.Is(refused, os.ErrNotExist) {
			return nil, nil, response{}, contract.NewUntrustedRuntimeDirectoryError(refused)
		}
		return nil, nil, response{}, noService(err)
	}
	return handshake(ctx, conn, request)
}

func handshake(ctx context.Context, conn net.Conn, request service.Request) (connection net.Conn, buffer *bufio.Reader, reply response, resultErr error) {
	accepted := false
	interrupted := make(chan struct{})
	var interruptErr error
	stop := context.AfterFunc(ctx, func() {
		defer close(interrupted)
		interruptErr = closeSocket(conn)
	})
	defer func() {
		if !stop() {
			<-interrupted
		}
		if ctx.Err() != nil {
			code := contract.CodeCancelled
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				code = contract.CodeTimeout
			}
			resultErr = contract.NewError(code, contract.Identity{}, errors.Join(ctx.Err(), resultErr, interruptErr))
			accepted = false
			connection, buffer, reply = nil, nil, response{}
		}
		if !accepted {
			resultErr = errors.Join(resultErr, closeSocket(conn))
		}
	}()
	deadline := time.Now().Add(2 * time.Minute)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, nil, response{}, err
	}
	data, err := json.Marshal(request)
	if err != nil || len(data)+1 > bridge.MaxFrame {
		return nil, nil, response{}, errors.New("management request exceeds size limit")
	}
	if _, err := conn.Write(append(data, '\n')); err != nil {
		return nil, nil, response{}, noService(err)
	}
	reader := bufio.NewReaderSize(conn, (4<<20)+1)
	line, err := reader.ReadSlice('\n')
	if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
		return nil, nil, response{}, noService(err)
	}
	if err != nil || len(line) > 4<<20 {
		return nil, nil, response{}, errors.New("invalid management response")
	}
	var result response
	if err := json.Unmarshal(line, &result); err != nil || result.Version != service.ProtocolVersion {
		return nil, nil, response{}, errUnsupportedResponse
	}
	accepted = true
	return conn, reader, result, nil
}

func control(ctx context.Context, runtimeDir string, request service.Request) (response, error) {
	conn, _, result, err := send(ctx, runtimeDir, request)
	if err != nil {
		return response{}, err
	}
	return result, conn.Close()
}

// attach forwards stdio to one service connection.
func attach(parent context.Context, runtimeDir string, request service.Request, stdin io.Reader, stdout io.Writer) (resultErr error) {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	conn, reader, result, err := send(ctx, runtimeDir, request)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, closeSocket(conn)) }()
	if result.Error != nil {
		return fmt.Errorf("%s: %s", result.Error.Code, result.Error.Message)
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() {
		if err := closeSocket(conn); err != nil {
			cancel(err)
		}
	})
	defer stop()
	inputDone := make(chan error, 1)
	go func() {
		_, err := io.Copy(conn, stdin)
		if closer, ok := conn.(interface{ CloseWrite() error }); ok {
			closeErr := closer.CloseWrite()
			// The owning LSP session may close immediately after exit, before
			// stdin EOF reaches this half-close. The read side still reports
			// any actual transport failure.
			if !errors.Is(closeErr, net.ErrClosed) && !errors.Is(closeErr, syscall.ENOTCONN) {
				err = errors.Join(err, closeErr)
			}
		} else {
			err = errors.Join(err, conn.Close())
		}
		inputDone <- err
	}()
	_, outputErr := io.Copy(stdout, reader)
	closeErr := closeSocket(conn)
	select {
	case inputErr := <-inputDone:
		return errors.Join(outputErr, closeErr, inputErr)
	default:
		return errors.Join(outputErr, closeErr)
	}
}

func closeSocket(conn net.Conn) error {
	err := conn.Close()
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

func human(out io.Writer, result response) error {
	if result.Error != nil {
		if _, err := fmt.Fprintf(out, "%s: %s\n", result.Error.Code, result.Error.Message); err != nil {
			return err
		}
		if len(result.Result) == 0 {
			return nil
		}
	}
	var data bytes.Buffer
	if err := json.Indent(&data, result.Result, "", "  "); err != nil {
		return err
	}
	_, err := fmt.Fprintln(out, data.String())
	return err
}
func write(stdout, stderr io.Writer, text string) int {
	if _, err := io.WriteString(stdout, text); err != nil {
		return fail(stderr, fmt.Errorf("write output: %w", err), exitFailure)
	}
	return exitOK
}
func fail(stderr io.Writer, err error, code int) int {
	if _, writeErr := fmt.Fprintf(stderr, "goplsd: %v\n", err); writeErr != nil {
		return exitFailure
	}
	return code
}
