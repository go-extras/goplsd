package cgotools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-extras/goplsd/internal/safefs"
	"github.com/go-extras/goplsd/internal/watch"
)

// MaxToolBytes allows universal compiler binaries such as Apple Clang 21
// while keeping the smaller limit for ordinary compiler inputs and outputs.
const MaxToolBytes = 512 << 20

const (
	compilerKey       = "GOPLSD_CGO_COMPILER"
	compilerAdapter   = "__goplsd-cgo-compiler"
	dependencyTarget  = "goplsd-cgo-headers"
	maxPreamble       = 256 << 10
	maxDependencies   = 256 << 10
	maxCompilerRecord = 1 << 20
	maxCompilerInput  = 256 << 20
)

type compilerConfig struct {
	Directory string
	Command   []string
	Original  string
	WorkDir   string
}

// ConfigureCompiler interposes on CC or CXX while retaining the selected
// launcher and options. An empty adapter selects the current executable.
// Go's private work directory bounds the files a dependency replay may restore.
func ConfigureCompiler(environment []string, directory, variable string, command []string, adapter string) ([]string, error) {
	self, err := quotedExecutable(adapter)
	if err != nil {
		return nil, err
	}
	config := compilerConfig{Directory: directory, Command: command, WorkDir: compilerWorkDir(directory)}
	for _, entry := range environment {
		if key, value, _ := strings.Cut(entry, "="); strings.EqualFold(key, variable) {
			config.Original = value
		}
	}
	settings, err := json.Marshal(config)
	if err != nil {
		return nil, err
	}
	if err := os.Mkdir(directory, 0o700); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(config.WorkDir, 0o700); err != nil {
		return nil, err
	}
	argument := variable
	// cmd/go adds the GNU Fortran runtime to the cgo link based on FC's
	// spelling. Keep that behavior when interposing on the launcher.
	if variable == "FC" && (config.Original == "" || strings.Contains(config.Original, "gfortran")) {
		argument = "FC-gfortran"
	}
	environment = append(slices.Clone(environment), compilerKey+"_"+variable+"="+string(settings),
		variable+"="+self+" "+compilerAdapter+" "+argument, "GOTMPDIR="+config.WorkDir)
	if observesAssembly() && variable != "FC" {
		preambles := compilerPreambleDir(config.WorkDir)
		if err := os.MkdirAll(preambles, 0o700); err != nil {
			return nil, err
		}
		environment = append(environment, "TMPDIR="+preambles)
	}
	return environment, nil
}

type compilerCall struct {
	Dir           string
	Args          []string
	Environment   []string
	Input         []byte
	InputModTime  time.Time `json:",omitzero"`
	Dependencies  []compilerFile
	DriverPlan    bool           `json:",omitempty"`
	DriverTools   []compilerFile `json:",omitempty"`
	Generated     []compilerWorkFile
	GeneratedDirs []string `json:",omitempty"`
	Confirmed     bool
	Search        [32]byte `json:",omitzero"`
	Link          bool
	Preprocessed  *preprocessorObservation `json:",omitempty"`
	Assembly      *objectObservation       `json:",omitempty"`
	Fortran       *fortranObservation      `json:",omitempty"`
}

type compilerFile struct {
	Path     string
	Physical string // empty if -MG named a missing header
	Digest   [sha256.Size]byte
	Proof    watch.FileDigestProof
	Tool     bool `json:",omitempty"`
}

func (f compilerFile) sizeLimit() int64 {
	if f.Tool {
		return MaxToolBytes
	}
	return maxCompilerInput
}

// cmd/go.gccToolID executes only the first word of CC, CXX or FC. It
// therefore omits the adapter arguments when asking for the version.
// A failed lookup isn't cached and is repeated for every dependent
// package. Forward just this read-only probe to the original executable,
// exactly as Go would, without recording a compilation.
func compilerProbe(args []string) string {
	if len(args) != 5 || args[0] != "-###" || args[1] != "-x" || args[3] != "-c" || args[4] != "-" {
		return ""
	}
	switch args[2] {
	case "c":
		return "CC"
	case "c++":
		return "CXX"
	case "f95":
		return "FC"
	}
	return ""
}

// runCompiler handles a compiler command from a private engine build cache.
// Preamble and translation-unit compilation actions consume a dependency
// proof. Other calls keep their original arguments and streams.
func runCompiler(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, bool) {
	variable := compilerProbe(args)
	isProbe := variable != ""
	if !isProbe {
		if len(args) < 2 || args[0] != compilerAdapter {
			return 0, false
		}
		variable = args[1]
		switch variable {
		case "CC", "CXX", "FC":
		case "FC-gfortran":
			variable = "FC"
		default:
			return 0, false
		}
	}
	key := compilerKey + "_" + variable
	setting := os.Getenv(key)
	if setting == "" {
		return 0, false
	}
	var config compilerConfig
	if json.Unmarshal([]byte(setting), &config) != nil || len(config.Command) == 0 ||
		!filepath.IsAbs(config.Command[0]) || !filepath.IsAbs(config.Directory) || config.WorkDir != compilerWorkDir(config.Directory) {
		return compilerFailure(stderr), true
	}
	dir, err := os.Getwd()
	if err != nil || (!isProbe && markUsed(config.Directory) != nil) {
		return compilerFailure(stderr), true
	}
	environment := slices.DeleteFunc(os.Environ(), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return name == key || strings.EqualFold(name, variable)
	})
	if config.Original != "" {
		environment = append(environment, variable+"="+config.Original)
	}
	if isProbe {
		call := compilerCall{Dir: dir, Environment: environment}
		return compilerExit(call.command(ctx, config.Command[:1], args), stdin, stdout, stderr), true
	}
	call := compilerCall{Dir: dir, Args: args[2:], Environment: environment}
	if variable == "FC" {
		if output := fortranOutput(call.Args, config.WorkDir); output >= 0 {
			return call.runObservedFortran(ctx, config, output, stderr), true
		}
	}
	if format := hostLinkFormat(); format != linkUnobserved {
		if output := cgoLinkOutput(call.Args, config.WorkDir); output >= 0 {
			return call.runObservedLink(ctx, config, format, output, stdout, stderr), true
		}
	}
	if _, observed := dependencyFlags(call.Args, config.WorkDir); !observed {
		if output := assemblyOutput(call.Args, config.WorkDir); output >= 0 {
			return call.runRawAssembly(ctx, config, output, stderr), true
		}
		if stdin == os.Stdin && stdout == os.Stdout && stderr == os.Stderr {
			if err := passthrough(config.Command, call.Args, environment); err != nil {
				return compilerFailure(stderr), true
			}
		}
		return compilerExit(call.command(ctx, config.Command, call.Args), stdin, stdout, stderr), true
	}
	if !call.namedSource(config.WorkDir) {
		call.Input, call.InputModTime, err = readPreamble(ctx, call.source(), stdin)
		if err != nil || len(call.Input) > maxPreamble {
			return compilerFailure(stderr), true
		}
	}
	if call.preprocesses(config.WorkDir, config.Command) {
		if _, defined := os.LookupEnv("SOURCE_DATE_EPOCH"); !defined {
			// Use the compiler action's start time for date and time
			// macros in both its actual input and later proofs.
			call.Environment = append(call.Environment, "SOURCE_DATE_EPOCH="+strconv.FormatInt(time.Now().Unix(), 10))
		}
	}
	return call.runObserved(ctx, config, stdout, stderr), true
}

// dependencyFlags retains the compiler's input options after removing the
// original output mode and path. The cmd/cgo type probes have flags such as
// -fno-builtin and -O0 that can select different headers from macro discovery.
func dependencyFlags(args []string, workDir string) ([]string, bool) {
	if options, standalone := compilationFlags(args, workDir); standalone {
		return options, true
	}
	if len(args) < 3 {
		return nil, false
	}
	source := args[len(args)-1]
	options := args[:len(args)-1]
	if source == "-" {
		if !slices.Contains(args[2:], "-xc") {
			return nil, false
		}
	} else if !filepath.IsAbs(source) || !strings.HasPrefix(filepath.Base(source), "cgo-gcc-input-") || filepath.Ext(source) != ".c" {
		return nil, false
	}
	if args[0] == "-E" && args[1] == "-dM" {
		return options[2:], true
	}
	if len(options) < 5 {
		return nil, false
	}
	if options[0] != "-w" || options[1] != "-Wno-error" || options[3] != "-gdwarf-2" || options[4] != "-c" {
		return nil, false
	}
	output, joined := strings.CutPrefix(options[2], "-o")
	if !joined || !strings.HasPrefix(filepath.Base(output), "_cgo_") || filepath.Ext(output) != ".o" {
		return nil, false
	}
	return slices.Concat(options[:2], options[3:4], options[5:]), true
}

// compilationFlags recognizes cmd/go's ccompile action. The output must
// belong to this session's Go build directory. Raw assembly and Fortran
// use other dependency mechanisms and are not preprocessed here.
func compilationFlags(args []string, workDir string) ([]string, bool) {
	if compileOutput(args, workDir) < 0 {
		return nil, false
	}
	switch filepath.Ext(args[len(args)-1]) {
	case ".c", ".C", ".cc", ".cpp", ".cxx", ".m", ".mm", ".S", ".sx":
		return args[:len(args)-4], true
	}
	return nil, false
}

// compileOutput recognizes cmd/go's output and source argument pairing.
func compileOutput(args []string, workDir string) int {
	if len(args) < 4 || workDir == "" {
		return -1
	}
	last := args[len(args)-4:]
	if last[0] != "-o" || last[2] != "-c" || !filepath.IsAbs(last[1]) || filepath.Ext(last[1]) != ".o" {
		return -1
	}
	output, err := filepath.Rel(workDir, last[1])
	if _, owned := goWorkPath(output); err != nil || !owned || filepath.Base(last[3]) != last[3] || strings.HasPrefix(last[3], "-") {
		return -1
	}
	return len(args) - 3
}

func (c compilerCall) namedSource(workDir string) bool {
	_, named := compilationFlags(c.Args, workDir)
	return named
}

func (c compilerCall) source() string { return c.Args[len(c.Args)-1] }

func readPreamble(ctx context.Context, source string, stdin io.Reader) (_ []byte, _ time.Time, resultErr error) {
	if source == "-" {
		data, err := io.ReadAll(io.LimitReader(stdin, maxPreamble+1))
		return data, time.Time{}, err
	}
	// Go rewrites stdin to a temporary C file to support compilers that
	// cannot read C on stdin. The original source directory is part of the
	// quoted include search and must be preserved during replay.
	if filepath.Dir(source) != filepath.Clean(os.TempDir()) {
		return nil, time.Time{}, errors.New("cgo preamble is outside the compiler temporary directory")
	}
	root, err := safefs.OpenRoot(filepath.Dir(source))
	if err != nil {
		return nil, time.Time{}, err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	data, info, err := safefs.ReadFile(ctx, root, filepath.Base(source), maxPreamble)
	if err != nil {
		return nil, time.Time{}, err
	}
	return data, info.ModTime(), nil
}

func compilerFailure(stderr io.Writer) int {
	//nolint:errcheck // Already reporting a compiler adapter failure.
	_, _ = io.WriteString(stderr, "goplsd could not verify the cgo compiler inputs\n")
	return 1
}

func (c compilerCall) command(ctx context.Context, command, flags []string) *exec.Cmd {
	// #nosec G204 G702 -- Go supplies the arguments and the admitted profile selects the tool. No shell is used.
	cmd := exec.CommandContext(ctx, command[0], append(slices.Clone(command[1:]), flags...)...)
	cmd.Dir, cmd.Env = c.Dir, c.Environment
	cmd.WaitDelay = time.Second
	return cmd
}

func compilerExit(cmd *exec.Cmd, stdin io.Reader, stdout, stderr io.Writer) int {
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	err := cmd.Run()
	if err == nil {
		return 0
	}
	if exited, ok := errors.AsType[*exec.ExitError](err); ok && exited.ExitCode() >= 0 {
		return exited.ExitCode()
	}
	return compilerFailure(stderr)
}

func (c *compilerCall) runObserved(ctx context.Context, config compilerConfig, stdout, stderr io.Writer) (exit int) {
	// Keep an unconfirmed record even when the proof cannot be assembled.
	// A failed adapter must not leave the session with an empty proof.
	defer func() {
		if err := compilerJournal.record(config.Directory, c.forReplay(config.WorkDir)); err != nil {
			exit = compilerFailure(stderr)
		}
	}()
	if err := c.observeDriverTools(ctx, config); err != nil {
		return compilerFailure(stderr)
	}
	inputs, err := c.observeInputs(ctx, config)
	if err != nil {
		return compilerFailure(stderr)
	}
	// Ask the real compiler action to emit its own dependency file. A
	// different selection after the initial probe must never be published.
	depfile, err := os.CreateTemp(filepath.Dir(config.Directory), "cgo-deps-")
	if err != nil {
		return compilerFailure(stderr)
	}
	path := depfile.Name()
	//nolint:errcheck // The owning cache also removes any remaining scratch files.
	defer os.Remove(path)
	if err := depfile.Close(); err != nil {
		return compilerFailure(stderr)
	}
	flags := compilerDependencyFile(c.Args, path)
	var status int
	output := assemblyOutput(c.Args, config.WorkDir)
	if inputs.assembly {
		output = c.inlineOutput(config.WorkDir)
	}
	if output >= 0 {
		if c.preambleOutput(config.WorkDir) < 0 {
			stdout = nil // cmd/go consumes combined output for named compilations
		}
		status, err = c.observeAssembly(ctx, config, flags, output, stdout, stderr)
		if err != nil {
			return compilerFailure(stderr)
		}
	} else {
		status = compilerExit(c.command(ctx, config.Command, flags), bytes.NewReader(c.Input), stdout, stderr)
	}
	c.Confirmed = ctx.Err() == nil && c.confirmSelection(ctx, config, path, inputs.paths, status) &&
		workFilesCurrent(ctx, config.WorkDir, c.Generated) &&
		c.confirmDriverTools(ctx, config.Command)
	if !c.Confirmed {
		return compilerFailure(stderr)
	}
	return status
}

func compilerDependencyFile(args []string, path string) []string {
	return slices.Insert(slices.Clone(args), len(args)-1, "-MD", "-MF", path, "-MT", dependencyTarget)
}

// forReplay retains the input text and search directory, so repeated cgo
// invocations need not keep independent records for their temporary names.
func (c compilerCall) forReplay(workDir string) compilerCall {
	c.Args = slices.Clone(c.Args)
	if c.namedSource(workDir) || assemblyOutput(c.Args, workDir) >= 0 || fortranOutput(c.Args, workDir) >= 0 {
		// Only the output path is transient. A named source is resolved
		// from the compiler's exact original working directory on replay.
		c.Args[len(c.Args)-3] = filepath.Join(workDir, "go-build0", "replay.o")
		return c
	}
	if output := c.preambleOutput(workDir); output >= 0 {
		c.Args[output] = "-o" + filepath.Join(workDir, "go-build0", "_cgo_replay.o")
	} else if c.Args[0] == "-w" {
		c.Args[2] = "-o_cgo_0.o"
	}
	if c.Preprocessed != nil || c.Assembly != nil {
		// Preprocessor output and debug data can contain the exact name.
		return c
	}
	if c.source() != "-" {
		c.Args[len(c.Args)-1] = filepath.Join(filepath.Dir(c.source()), "cgo-gcc-input-replay.c")
	}
	return c
}

func (c compilerCall) confirmSelection(ctx context.Context, config compilerConfig, path string, expected []string, status int) (match bool) {
	root, err := safefs.OpenRoot(filepath.Dir(path))
	if err != nil {
		return false
	}
	defer func() { match = root.Close() == nil && match }()
	data, _, err := safefs.ReadFile(ctx, root, filepath.Base(path), maxDependencies)
	if err != nil && (status == 0 || !errors.Is(err, os.ErrNotExist)) {
		return false
	}
	var selected []string
	if len(data) != 0 {
		selected, err = dependencyPaths(c.Dir, data)
		if err != nil {
			return false
		}
		if !c.namedSource(config.WorkDir) {
			selected = withoutSource(selected, c.source())
		}
		if slices.Equal(selected, expected) {
			return true
		}
	}
	if status == 0 {
		return false
	}
	// An error can leave no dependency file or a partial one if the
	// compiler stops at the failing include. Reject unexpected paths,
	// then recheck the complete selection to retain the diagnostic.
	for _, path := range selected {
		if _, present := slices.BinarySearch(expected, path); !present {
			return false
		}
	}
	current, err := c.listDependencies(ctx, config.Command, c.source(), config.WorkDir)
	return err == nil && slices.Equal(current, expected)
}

// listDependencies resolves includes with the original input and flags.
// This detects a previously absent candidate becoming the
// winner, even if the old winner and its containing directory never change.
func (c compilerCall) listDependencies(ctx context.Context, compiler []string, source, workDir string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	options, observed := dependencyFlags(c.Args, workDir)
	if !observed {
		return nil, errors.New("unsupported cgo compiler action")
	}
	flags := append(slices.Clone(options), "-M", "-MG", "-MF", "-", "-MT", dependencyTarget, source)
	cmd := c.command(ctx, compiler, flags)
	output := &limitedOutput{cancel: cancel, limit: maxDependencies}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(c.Input), output, io.Discard
	// The preprocessor may report a diagnostic (for example #error) and
	// still emit a valid dependency list. A missing list is not proof.
	err := cmd.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if _, exited := errors.AsType[*exec.ExitError](err); err != nil && !exited {
		return nil, err
	}
	paths, err := dependencyPaths(c.Dir, output.buffer.Bytes())
	if !c.namedSource(workDir) {
		paths = withoutSource(paths, source)
	}
	return paths, err
}

// The action's ephemeral source is already represented by Input. Do not
// treat its inevitable removal as an input change.
func withoutSource(paths []string, source string) []string {
	resolved, err := filepath.EvalSymlinks(source)
	return slices.DeleteFunc(paths, func(path string) bool { return path == source || err == nil && path == resolved })
}

func (c compilerCall) replay(ctx context.Context, compiler []string, workDir string) (_ []string, resultErr error) {
	if len(c.Generated) != 0 {
		cleanup, err := restoreCompilerWork(workDir, c.Generated)
		if err != nil {
			return nil, err
		}
		defer func() { resultErr = errors.Join(resultErr, cleanup()) }()
		defer func() {
			if resultErr == nil && !workFilesCurrent(ctx, workDir, c.Generated) {
				resultErr = safefs.ErrChanged
			}
		}()
	}
	source := c.source()
	if source != "-" && !c.namedSource(workDir) && assemblyOutput(c.Args, workDir) < 0 {
		if c.Preprocessed != nil || c.Assembly != nil {
			finish, err := restoreCompilerPreamble(ctx, workDir, source, c.Input, c.InputModTime)
			if err != nil {
				return nil, err
			}
			defer func() { resultErr = errors.Join(resultErr, finish()) }()
		} else {
			// Preserve the quoted include search directory.
			file, err := os.CreateTemp(filepath.Dir(source), "goplsd-cgo-input-*.c")
			if err != nil {
				return nil, err
			}
			source = file.Name()
			defer func() { resultErr = errors.Join(resultErr, os.Remove(source)) }()
			_, err = file.Write(c.Input)
			if err := errors.Join(err, file.Close()); err != nil {
				return nil, err
			}
		}
	}
	start := elapsed524()
	var driver, object int64
	defer func() {
		log524("stages", c.Assembly != nil, len(c.Input), len(c.Dependencies), driver, object, elapsed524()-start-driver-object)
	}()
	if err := c.verifyDriverPlan(ctx, compiler, source); err != nil {
		return nil, err
	}
	if c.Assembly != nil {
		driver = elapsed524() - start
		if err := c.replayAssembly(ctx, compiler, workDir); err != nil {
			return nil, err
		}
		object = elapsed524() - start - driver
		if _, observed := dependencyFlags(c.Args, workDir); !observed {
			return nil, nil // raw assembly has no preprocessor dependency report
		}
	}
	if c.Preprocessed == nil {
		return c.listDependencies(ctx, compiler, source, workDir)
	}
	inputs, err := c.compilerInputs(ctx, compiler, source, workDir)
	if err != nil {
		return nil, err
	}
	if inputs.assembly && c.Assembly == nil || !samePreprocessing(c.Preprocessed, inputs.processed) {
		return nil, safefs.ErrChanged
	}
	return inputs.paths, nil
}

func observeCompilerFile(ctx context.Context, path string) (compilerFile, error) {
	return compilerFile{Path: path}.observe(ctx)
}

func (f compilerFile) observe(ctx context.Context) (compilerFile, error) {
	physical, err := filepath.EvalSymlinks(f.Path)
	if errors.Is(err, os.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return f, err
	}
	f.Physical = physical
	f.Digest, f.Proof, err = watch.ProveFileDigest(ctx, physical, f.sizeLimit())
	if err != nil {
		return f, err
	}
	if !f.stillBound() {
		return f, safefs.ErrChanged
	}
	return f, nil
}

func (f compilerFile) stillBound() bool {
	if f.Physical == "" {
		// Stat follows the path like the compiler and detects a new
		// candidate without resolving every directory component in Go.
		_, err := os.Stat(f.Path)
		return errors.Is(err, os.ErrNotExist)
	}
	if f.Physical == f.Path && safefs.IsDirectPath(f.Path) {
		return true
	}
	physical, err := filepath.EvalSymlinks(f.Path)
	return err == nil && physical == f.Physical
}

func (f compilerFile) current(ctx context.Context) bool {
	if bound := f.stillBound(); !bound || f.Physical == "" {
		return bound
	}
	if f.Proof != (watch.FileDigestProof{}) {
		return f.Proof.Matches(ctx, f.Physical, f.sizeLimit()) && f.stillBound()
	}
	digest, _, err := watch.ProveFileDigest(ctx, f.Physical, f.sizeLimit())
	return err == nil && digest == f.Digest && f.stillBound()
}

// CompilerCurrent rechecks recorded compiler actions and their inputs. Calls
// for journals sharing a private Go work directory must be serialized while
// they restore its generated inputs.
func CompilerCurrent(ctx context.Context, directory string, compiler []string) (bool, error) {
	return (*CompilerVerifier)(nil).Current(ctx, directory, compiler)
}

// CompilerVerifier belongs to one session's compiler. The owner serializes
// Current with all other compiler replays that share its private work files.
type CompilerVerifier struct {
	proof  *compilerSelection
	replay []string // journal records requiring a full replay even on a hit
}

// A failed preprocessor, for example, can omit its dependency report.
// Replay each action without a complete proof on every use, independently
// of the actions for which the input and search checks are sufficient.
func (v *CompilerVerifier) carry(ctx context.Context, name string, call compilerCall) bool {
	if v == nil {
		return false
	}
	if !v.proof.capture(ctx, call) {
		v.replay = append(v.replay, name)
		return false
	}
	return v.proof.carried(call)
}

// Current runs the same journal and input checks as CompilerCurrent. On
// supported filesystems it can retain verified compiler observations while
// the toolchain, input generations and search candidates remain unchanged.
func (v *CompilerVerifier) Current(ctx context.Context, directory string, compiler []string) (bool, error) {
	t0 := elapsed524()
	log524("current", t0)
	defer func() { log524("took", elapsed524()-t0) }()
	workDir := compilerWorkDir(directory)
	return compilerJournal.verify(ctx, directory, func(root *os.Root, names []string) (bool, error) {
		var next *CompilerVerifier
		if v != nil {
			if v.proof != nil && v.proof.matches(ctx, root, names, compiler) {
				if len(v.replay) == 0 {
					return true, nil
				}
				// The compiler may have run for some time. Check the
				// retained part again before accepting the entire journal.
				ok, err := compilerRecordsCurrent(ctx, root, v.replay, compiler, workDir, nil)
				if !ok || err != nil {
					return false, err
				}
				return v.proof.matches(ctx, root, names, compiler), ctx.Err()
			}
			*v = CompilerVerifier{}
			if proof := newCompilerSelection(ctx, root, names, compiler, workDir); proof != nil {
				next = &CompilerVerifier{proof: proof}
			}
		}
		ok, err := compilerRecordsCurrent(ctx, root, names, compiler, workDir, next)
		if ok && err == nil && next != nil && len(next.replay) < len(names) {
			if !next.proof.matches(ctx, root, names, compiler) {
				if next.proof.requiresFence() {
					return compilerRecordsCurrent(ctx, root, names, compiler, workDir, nil)
				}
				return true, nil
			}
			next.proof.releaseSources()
			*v = *next
		}
		return ok, err
	})
}

func compilerRecordsCurrent(ctx context.Context, root *os.Root, names, compiler []string, workDir string, next *CompilerVerifier) (bool, error) {
	log524("records", len(names), elapsed524())
	files := make(map[compilerFile]struct{})
	var objectReplays []string
	check := func(name string, deferReplay bool) (bool, error) {
		data, _, err := safefs.ReadFile(ctx, root, name, maxCompilerRecord)
		if err != nil {
			return false, err
		}
		var call compilerCall
		if json.Unmarshal(data, &call) != nil || name != recordName(data) ||
			!filepath.IsAbs(call.Dir) || len(call.Input) > maxPreamble {
			return false, errors.New("invalid cgo compiler observation")
		}
		if !call.Confirmed {
			return false, nil
		}
		if deferReplay && (call.Assembly != nil || call.Fortran != nil) {
			objectReplays = append(objectReplays, name)
			return true, nil
		}
		if next.carry(ctx, name, call) {
			for _, f := range call.DriverTools {
				files[f] = struct{}{}
			}
			for _, f := range call.Dependencies {
				files[f] = struct{}{}
			}
			return true, nil
		}
		return call.currentSelection(ctx, compiler, workDir, files)
	}
	for _, name := range names {
		if current, err := check(name, true); !current || err != nil {
			return false, err
		}
	}
	if len(objectReplays) != 0 {
		// Check data generations cheaply before replaying objects. A
		// header edit can invalidate the session without changing the
		// preprocessor's selection. Recheck all files after the replay.
		for file := range files {
			if file.Proof != (watch.FileDigestProof{}) && !file.Proof.Matches(ctx, file.Physical, file.sizeLimit()) {
				return false, ctx.Err()
			}
		}
		for _, name := range objectReplays {
			if current, err := check(name, false); !current || err != nil {
				return false, err
			}
		}
	}
	log524("unique files", len(files), elapsed524())
	// Verify the file observations after all dependency lookups. The same
	// file may have been selected by several compiler actions.
	for file := range files {
		if !file.current(ctx) {
			return false, ctx.Err()
		}
	}
	return true, nil
}

func (c compilerCall) currentSelection(ctx context.Context, compiler []string, workDir string, files map[compilerFile]struct{}) (bool, error) {
	t0 := elapsed524()
	defer func() {
		log524("call", c.Assembly != nil, c.Link, c.Preprocessed != nil, len(c.Input), len(c.Dependencies), len(c.Generated), elapsed524()-t0)
	}()
	for _, file := range c.DriverTools {
		files[file] = struct{}{}
	}
	for _, file := range c.Dependencies {
		files[file] = struct{}{}
	}
	if c.Link {
		err := c.verifyLinkDriverPlan(ctx, compiler, workDir)
		return err == nil, ctx.Err()
	}
	if c.Fortran != nil {
		return c.fortranCurrent(ctx, compiler, workDir, files)
	}
	if _, observed := dependencyFlags(c.Args, workDir); !observed && c.Assembly == nil {
		return false, errors.New("invalid cgo compiler observation")
	}
	expected := make([]string, 0, len(c.Dependencies)+len(c.Generated))
	for _, file := range c.Dependencies {
		expected = append(expected, file.Path)
	}
	for _, file := range c.Generated {
		expected = append(expected, filepath.Join(workDir, file.Name))
	}
	slices.Sort(expected)
	selected, err := c.replay(ctx, compiler, workDir)
	if errors.Is(err, errCompilerWorkRetired) && ctx.Err() == nil {
		// The first attempt observed a live work directory. Its owner
		// has since removed it, so replay can restore the recorded inputs.
		selected, err = c.replay(ctx, compiler, workDir)
	}
	if err != nil || !slices.Equal(selected, expected) {
		return false, ctx.Err()
	}
	return true, nil
}

func dependencyPaths(dir string, data []byte) ([]string, error) {
	body, ok := bytes.CutPrefix(data, []byte(dependencyTarget+":"))
	if !ok {
		return nil, errors.New("invalid compiler dependency output")
	}
	var paths []string
	var word []byte
	for i := 0; i < len(body); i++ {
		ch := body[i]
		switch ch {
		case '\\':
			if i+1 == len(body) {
				return nil, errors.New("unterminated compiler dependency escape")
			}
			i++
			switch body[i] {
			case '\r':
				if i+1 == len(body) || body[i+1] != '\n' {
					return nil, errors.New("invalid compiler dependency continuation")
				}
				i++
				continue
			case '\n':
				continue
			case ' ', '\t', '#', '\\':
				ch = body[i]
			default:
				// Clang may print unescaped Windows path separators.
				word = append(word, '\\')
				ch = body[i]
			}
		case '$':
			if i+1 == len(body) || body[i+1] != '$' {
				return nil, errors.New("unexpected compiler dependency variable")
			}
			i++
		case ' ', '\t', '\r', '\n':
			if len(word) != 0 {
				paths = append(paths, dependencyPath(dir, string(word)))
				word = word[:0]
			}
			continue
		case 0:
			return nil, errors.New("invalid compiler dependency byte")
		}
		word = append(word, ch)
	}
	if len(word) != 0 {
		paths = append(paths, dependencyPath(dir, string(word)))
	}
	slices.Sort(paths)
	return slices.Compact(paths), nil
}

func dependencyPath(dir, name string) string {
	if filepath.IsAbs(name) {
		return filepath.Clean(name)
	}
	return filepath.Join(dir, name)
}

var diagFile524 *os.File
var diag524Start = time.Now()

func init() {
	if len(os.Args) > 1 && os.Args[1] == "serve" {
		diagFile524, _ = os.CreateTemp("/tmp", "replay524-*.txt")
	}
}
func elapsed524() int64 { return time.Since(diag524Start).Milliseconds() }
func log524(a ...any) {
	if diagFile524 != nil {
		fmt.Fprintln(diagFile524, a...)
	}
}
