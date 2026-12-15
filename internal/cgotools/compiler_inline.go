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
	paths     []string
	assembly  bool
	processed *preprocessorObservation
}

func (c compilerCall) discoversMacros(workDir string) bool {
	return workDir != "" && observesAssembly() && len(c.Args) >= 3 && c.Args[0] == "-E" && c.Args[1] == "-dM"
}

func (c compilerCall) preprocesses(workDir string) bool {
	return c.inlineOutput(workDir) >= 0 || c.discoversMacros(workDir)
}

func (c compilerCall) compilerInputs(ctx context.Context, compiler []string, source, workDir string) (compilerInputs, error) {
	if !c.preprocesses(workDir) {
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
	var source assemblyProbe
	digest, diagnostic := sha256.New(), sha256.New()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(c.Input), io.MultiWriter(&source, digest), diagnostic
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
		paths: paths, assembly: source.possible && c.inlineOutput(workDir) >= 0, processed: observation,
	}, err
}

// Recognize the common part of asm, __asm and __asm__ after macro
// expansion. A false positive only selects a full-object proof.
type assemblyProbe struct {
	tail     string
	possible bool
}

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
