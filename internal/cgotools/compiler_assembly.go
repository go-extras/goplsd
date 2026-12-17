package cgotools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/go-extras/goplsd/internal/safefs"
	"github.com/go-extras/goplsd/internal/watch"
)

// An object observation records the bytes Go will link and the diagnostics
// of the compiler action.
type objectObservation struct {
	Status           int
	Object           [sha256.Size]byte
	Diagnostic       [sha256.Size]byte
	NoAssemblyInputs bool `json:",omitempty"`
}

func observesAssembly() bool { return runtime.GOOS == "darwin" || runtime.GOOS == "linux" }

func assemblyOutput(args []string, workDir string) int {
	if !observesAssembly() {
		return -1
	}
	output := compileOutput(args, workDir)
	if output < 0 {
		return -1
	}
	switch filepath.Ext(args[len(args)-1]) {
	case ".s", ".S", ".sx":
		return output
	}
	return -1
}

func (c *compilerCall) runRawAssembly(ctx context.Context, config compilerConfig, output int, stderr io.Writer) int {
	status := 0
	err := c.observeDriverTools(ctx, config)
	if err == nil {
		status, err = c.observeAssembly(ctx, config, c.Args, output, nil, stderr)
	}
	c.Confirmed = err == nil && c.confirmDriverTools(ctx, config.Command)
	if saveErr := compilerJournal.record(config.Directory, c.forReplay(config.WorkDir)); saveErr != nil || !c.Confirmed {
		return compilerFailure(stderr)
	}
	return status
}

func (c *compilerCall) observeAssembly(ctx context.Context, config compilerConfig, flags []string, output int, stdout, stderr io.Writer) (int, error) {
	observed, diagnostics, err := c.assemble(ctx, config.Command, config.WorkDir, flags, output, stdout, false)
	if err != nil {
		return 0, err
	}
	if _, err := stderr.Write(diagnostics); err != nil {
		return 0, err
	}
	c.Assembly = &observed
	return observed.Status, nil
}

func (c compilerCall) replayAssembly(ctx context.Context, compiler []string, workDir string) error {
	if c.Assembly.NoAssemblyInputs && c.Preprocessed != nil && c.Preprocessed.Status == 0 &&
		c.systemAssembler(compiler, workDir) {
		// The driver plan, preprocessor output and selected files are
		// checked independently by replay and compilerRecordsCurrent.
		return nil
	}
	output := assemblyOutput(c.Args, workDir)
	if output < 0 {
		output = c.inlineOutput(workDir)
	}
	if output < 0 {
		return errors.New("invalid cgo assembly observation")
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	var stdout io.Writer
	if c.preambleOutput(workDir) >= 0 {
		stdout = io.Discard
	}
	observed, _, err := c.assemble(ctx, compiler, workDir, c.Args, output, stdout, true)
	if err != nil {
		return err
	}
	// NoAssemblyInputs describes the evidence available for skipping a
	// replay. A full replay compares the actual object and diagnostics.
	saved := *c.Assembly
	saved.NoAssemblyInputs = false
	if saved != observed {
		return safefs.ErrChanged
	}
	return nil
}

// Assembler directives can read files after preprocessing. Compare the
// complete action so those inputs can invalidate a result as well.
func (c compilerCall) assemble(ctx context.Context, compiler []string, workDir string, flags []string, output int, stdout io.Writer, replay bool) (_ objectObservation, _ []byte, resultErr error) {
	scratch, err := os.MkdirTemp(filepath.Dir(workDir), "cgo-assembly-")
	if err != nil {
		return objectObservation{}, nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, os.RemoveAll(scratch)) }()
	object := strings.TrimPrefix(flags[output], "-o")
	if replay {
		prefix := strings.TrimSuffix(flags[output], object)
		flags = slices.Clone(flags)
		object = filepath.Join(scratch, "replay.o")
		flags[output] = prefix + object
		if _, observed := dependencyFlags(c.Args, workDir); observed {
			flags = compilerDependencyFile(flags, filepath.Join(scratch, "replay.d"))
		}
	}
	temp := scratch
	if runtime.GOOS == "darwin" && assemblyOutput(c.Args, workDir) >= 0 {
		// Apple clang can put the temporary directory in the assembly
		// source's DWARF line table. Keep the same private compiler
		// TMPDIR on both passes so object comparison includes that table.
		// Replay outputs still go in this invocation's own scratch directory.
		temp = compilerPreambleDir(workDir)
	}
	report := !replay && c.systemAssembler(compiler, workDir)
	if report {
		flags = slices.Insert(slices.Clone(flags), len(flags)-1, "-Xassembler", "--MD", "-Xassembler", filepath.Join(scratch, "as.d"),
			"-time="+filepath.Join(scratch, "stages"))
	}
	result, diagnostics, err := c.captureObject(ctx, compiler, flags, object, temp, stdout)
	if err == nil && report {
		result.NoAssemblyInputs = c.assemblerReport(ctx, scratch, object, workDir, result.Status)
	}
	return result, diagnostics, err
}

func (c compilerCall) captureObject(ctx context.Context, compiler, flags []string, output, scratch string, stdout io.Writer) (objectObservation, []byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := c.command(ctx, compiler, flags)
	cmd.Env = append(slices.Clone(cmd.Env), "TMPDIR="+scratch)
	outputText := &limitedOutput{cancel: cancel, limit: maxDependencies}
	// cmd/go reads combined compiler output.
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(c.Input), outputText, outputText
	if stdout != nil {
		cmd.Stdout = stdout // cmd/cgo consumes stderr separately for type probes.
	}
	err := cmd.Run()
	if ctx.Err() != nil {
		return objectObservation{}, nil, ctx.Err()
	}
	observation := objectObservation{}
	if err != nil {
		exited, ok := errors.AsType[*exec.ExitError](err)
		if !ok || exited.ExitCode() < 0 {
			return objectObservation{}, nil, err
		}
		observation.Status = exited.ExitCode()
	} else {
		observation.Object, _, err = watch.ProveFileDigest(ctx, output, maxCompilerInput)
		if err != nil {
			return objectObservation{}, nil, err
		}
	}
	diagnostics := outputText.buffer.Bytes()
	observation.Diagnostic = assemblyDiagnosticDigest(diagnostics, output, scratch)
	return observation, diagnostics, nil
}

func assemblyDiagnosticDigest(diagnostics []byte, output, scratch string) [sha256.Size]byte {
	diagnostics = bytes.ReplaceAll(diagnostics, []byte(output), []byte("<object>"))
	// Apple clang describes its randomly named assembly intermediate in
	// diagnostics. Normalize only files in this invocation's private TMPDIR.
	if len(diagnostics) != 0 {
		temporarySource := regexp.MustCompile(regexp.QuoteMeta(scratch+string(filepath.Separator)) + `[^:\r\n]+\.s:`)
		diagnostics = temporarySource.ReplaceAll(diagnostics, []byte("<assembly>:"))
	}
	return sha256.Sum256(diagnostics)
}
