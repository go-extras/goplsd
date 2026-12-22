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
	"runtime"
	"slices"
	"strings"

	"github.com/go-extras/goplsd/internal/safefs"
)

func (c compilerCall) inlineOutput(workDir string) int {
	if !observesAssembly() {
		return -1
	}
	if !c.namedSource(workDir) {
		return c.preambleOutput(workDir)
	}
	switch filepath.Ext(c.source()) {
	case ".c", ".C", ".cc", ".cpp", ".cxx", ".m", ".mm":
		return compileOutput(c.Args, workDir)
	}
	return -1
}

func (c compilerCall) preambleOutput(workDir string) int {
	if workDir == "" || len(c.Args) < 5 || c.Args[0] != "-w" || c.namedSource(workDir) {
		return -1
	}
	if _, observed := dependencyFlags(c.Args, workDir); !observed {
		return -1
	}
	output := strings.TrimPrefix(c.Args[2], "-o")
	if relative, err := filepath.Rel(workDir, output); err == nil {
		if _, owned := goWorkPath(relative); owned {
			return 2
		}
	}
	return -1
}

type preprocessorObservation struct {
	Output     [sha256.Size]byte
	Diagnostic [sha256.Size]byte `json:",omitzero"`
	Status     int
}

func samePreprocessing(saved, current *preprocessorObservation) bool {
	if saved == nil || current == nil {
		return saved == current
	}
	return *saved == *current
}

type compilerInputs struct {
	paths      []string
	assembly   bool
	directives bool // an assembly source may read files or build such a directive
	processed  *preprocessorObservation
}

func (c compilerCall) discoversMacros(workDir string) bool {
	return workDir != "" && observesAssembly() && len(c.Args) >= 3 && c.Args[0] == "-E" && c.Args[1] == "-dM"
}

func (c compilerCall) preprocesses(workDir string, compiler []string) bool {
	return c.inlineOutput(workDir) >= 0 || c.discoversMacros(workDir) ||
		(assemblyOutput(c.Args, workDir) >= 0 && filepath.Ext(c.source()) == ".S" && (gccTarget(compiler) != "" || c.appleAssembly(compiler)))
}

// observeInputs avoids expanding large C macros a second time when the
// native toolchain can account for the entire header search. GCC -M does
// not cover __has_include or assembler reads by itself. Require the search
// record and an object observation, including the actual compiler's own
// dependency file. If any lookup cannot be pinned, use the expanded form.
func (c *compilerCall) observeInputs(ctx context.Context, config compilerConfig) (compilerInputs, error) {
	if c.dependencyProbe(config) {
		probe := *c
		paths, err := probe.listDependencies(ctx, config.Command, probe.source(), config.WorkDir)
		if err == nil && probe.observeDependencies(ctx, config.WorkDir, paths) == nil &&
			probe.systemAssembler(config.Command, config.WorkDir) {
			probe.bindSearch(ctx, config)
			if probe.Search != ([32]byte{}) {
				*c = probe
				return compilerInputs{paths: paths, assembly: true}, nil
			}
		}
	}
	inputs, err := c.compilerInputs(ctx, config.Command, c.source(), config.WorkDir)
	if err != nil {
		return compilerInputs{}, err
	}
	if err := c.observeDependencies(ctx, config.WorkDir, inputs.paths); err != nil {
		return compilerInputs{}, err
	}
	c.Preprocessed = inputs.processed
	c.bindSearch(ctx, config)
	return inputs, nil
}

func (c compilerCall) dependencyProbe(config compilerConfig) bool {
	return c.DriverPlan && len(c.DriverTools) == 2 && filepath.Ext(c.source()) == ".c" &&
		c.inlineOutput(config.WorkDir) >= 0 && !c.discoversMacros(config.WorkDir) && gccTarget(config.Command) != ""
}

func (c compilerCall) compilerInputs(ctx context.Context, compiler []string, source, workDir string) (compilerInputs, error) {
	if !c.preprocesses(workDir, compiler) {
		paths, err := c.listDependencies(ctx, compiler, source, workDir)
		return compilerInputs{paths: paths}, err
	}
	inputs, err := c.inspectTranslationUnit(ctx, compiler, source, workDir)
	if err != nil || inputs.processed.Status == 0 {
		return inputs, err
	}
	// A failing preprocessor may omit the report. Resolve missing
	// headers with -MG and keep the original compiler diagnostic.
	inputs.paths, err = c.listDependencies(ctx, compiler, source, workDir)
	inputs.assembly = c.inlineOutput(workDir) >= 0
	return inputs, err
}

func (c compilerCall) inspectTranslationUnit(ctx context.Context, compiler []string, input, workDir string) (_ compilerInputs, resultErr error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	scratch, err := os.MkdirTemp(filepath.Dir(workDir), "cgo-preprocess-")
	if err != nil {
		return compilerInputs{}, err
	}
	defer func() { resultErr = errors.Join(resultErr, os.RemoveAll(scratch)) }()
	path := filepath.Join(scratch, "inputs.d")
	options, _ := dependencyFlags(c.Args, workDir)
	flags := slices.Clone(options)
	if c.discoversMacros(workDir) {
		flags = append(flags, "-dM")
	}
	flags = append(flags, "-E", "-o", "-", "-MD", "-MF", path, "-MT", dependencyTarget, input)
	cmd := c.command(ctx, compiler, flags)
	var source interface {
		io.Writer
		needsObject() bool
	} = &assemblyProbe{}
	apple := c.appleAssembly(compiler)
	if runtime.GOOS == "darwin" && c.clangC(compiler) {
		source = &clangAssemblyProbe{}
	} else if apple {
		source = &directiveProbe{}
	}
	digest, diagnostic := sha256.New(), sha256.New()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(c.Input), io.MultiWriter(source, digest), diagnostic
	runErr := cmd.Run()
	observation := &preprocessorObservation{}
	copy(observation.Output[:], digest.Sum(nil))
	if runErr != nil {
		if ctx.Err() != nil {
			return compilerInputs{}, ctx.Err()
		}
		exited, ok := errors.AsType[*exec.ExitError](runErr)
		if !ok || exited.ExitCode() < 0 {
			return compilerInputs{}, runErr
		}
		observation.Status = exited.ExitCode()
		copy(observation.Diagnostic[:], diagnostic.Sum(nil))
		return compilerInputs{processed: observation}, nil
	}
	root, err := safefs.OpenRoot(scratch)
	if err != nil {
		return compilerInputs{}, err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	data, _, err := safefs.ReadFile(ctx, root, filepath.Base(path), maxDependencies)
	if err != nil {
		return compilerInputs{}, err
	}
	paths, err := dependencyPaths(c.Dir, data)
	if !c.namedSource(workDir) {
		paths = withoutSource(paths, input)
	}
	return compilerInputs{
		paths: paths, assembly: source.needsObject() && c.inlineOutput(workDir) >= 0, processed: observation,
		directives: !apple || source.needsObject(),
	}, err
}

// Recognize the common part of asm, __asm and __asm__ after macro
// expansion. A false positive only selects a full-object proof.
type assemblyProbe struct {
	tail     string
	possible bool
}

func (p *assemblyProbe) needsObject() bool { return p.possible }

func (p *assemblyProbe) Write(data []byte) (int, error) {
	if !p.possible {
		prefix := p.tail + string(data[:min(2, len(data))])
		p.possible = strings.Contains(prefix, "asm") || bytes.Contains(data, []byte("asm"))
		if len(data) >= 2 {
			p.tail = string(data[len(data)-2:])
		} else {
			p.tail = prefix[max(0, len(prefix)-2):]
		}
	}
	return len(data), nil
}
