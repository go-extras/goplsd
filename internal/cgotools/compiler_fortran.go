package cgotools

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/go-extras/goplsd/internal/safefs"
	"github.com/go-extras/goplsd/internal/watch"
)

// isGNUFortran identifies the frontend whose module output and search order
// the replay can verify.
func isGNUFortran(ctx context.Context, command []string, dir string, environment []string) bool {
	if len(command) == 0 || runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	call := compilerCall{Dir: dir, Environment: append(slices.Clone(environment), "LC_ALL=C")}
	cmd := call.command(ctx, command, []string{"--version"})
	output := &limitedOutput{cancel: cancel, limit: maxDependencies}
	cmd.Stdout = output
	if err := cmd.Run(); err != nil {
		return false
	}
	for line := range bytes.Lines(output.buffer.Bytes()) {
		if bytes.HasPrefix(line, []byte("GNU Fortran ")) {
			return true
		}
	}
	return false
}

type fortranObservation struct {
	Object  objectObservation
	Modules []fortranModule
}

type fortranModule struct {
	Name   string
	Digest [sha256.Size]byte
}

func fortranOutput(args []string, workDir string) int {
	output := compileOutput(args, workDir)
	if output < 0 {
		return -1
	}
	switch filepath.Ext(args[len(args)-1]) {
	case ".f", ".F", ".for", ".f90":
		return output
	}
	return -1
}

func (c *compilerCall) runObservedFortran(ctx context.Context, config compilerConfig, output int, stderr io.Writer) (exit int) {
	defer func() {
		if err := recordObservation(config.Directory, c.forReplay(config.WorkDir), maxCompilerRecord); err != nil {
			exit = compilerFailure(stderr)
		}
	}()
	if !isGNUFortran(ctx, config.Command, c.Dir, c.Environment) {
		return compilerFailure(stderr)
	}
	scratch, err := os.MkdirTemp(filepath.Dir(config.WorkDir), "cgo-fortran-")
	if err != nil {
		return compilerFailure(stderr)
	}
	//nolint:errcheck // The owning cache also removes any remaining scratch files.
	defer os.RemoveAll(scratch)
	c.GeneratedDirs, err = fortranWorkDirs(config.WorkDir, slices.Concat(config.Command[1:], c.Args))
	if err != nil {
		return compilerFailure(stderr)
	}
	actual, diagnostics, err := c.captureObject(ctx, config.Command, fortranObjectFlags(c.Args), c.Args[output], scratch, nil)
	if err != nil {
		return compilerFailure(stderr)
	}
	if _, err := stderr.Write(diagnostics); err != nil {
		return compilerFailure(stderr)
	}
	observed, moduleDir, err := c.replayFortran(ctx, config.Command, config.WorkDir, output)
	if err != nil || observed.Object != actual {
		return compilerFailure(stderr)
	}
	modules, err := c.fortranModuleInputs(observed.Modules, moduleDir)
	if err != nil {
		return compilerFailure(stderr)
	}
	for _, module := range modules {
		if !module.current(ctx) {
			return compilerFailure(stderr)
		}
	}
	c.Fortran, c.Confirmed = &observed, true
	return actual.Status
}

func (c compilerCall) fortranCurrent(ctx context.Context, compiler []string, workDir string, files map[compilerFile]struct{}) (bool, error) {
	output := fortranOutput(c.Args, workDir)
	if output < 0 {
		return false, errors.New("invalid cgo Fortran observation")
	}
	current, moduleDir, err := c.replayFortran(ctx, compiler, workDir, output)
	if errors.Is(err, errCompilerWorkRetired) && ctx.Err() == nil {
		current, moduleDir, err = c.replayFortran(ctx, compiler, workDir, output)
	}
	if err != nil || c.Fortran.Object != current.Object || !slices.Equal(c.Fortran.Modules, current.Modules) {
		return false, ctx.Err()
	}
	modules, err := c.fortranModuleInputs(current.Modules, moduleDir)
	if err != nil {
		return false, ctx.Err()
	}
	for _, module := range modules {
		files[module] = struct{}{}
	}
	return true, nil
}

func (c compilerCall) replayFortran(ctx context.Context, compiler []string, workDir string, output int) (_ fortranObservation, _ string, resultErr error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	if len(c.GeneratedDirs) != 0 {
		cleanup, err := restoreCompilerWork(workDir, nil, c.GeneratedDirs...)
		if err != nil {
			return fortranObservation{}, "", err
		}
		defer func() { resultErr = errors.Join(resultErr, cleanup()) }()
	}
	scratch, err := os.MkdirTemp(filepath.Dir(workDir), "cgo-fortran-")
	if err != nil {
		return fortranObservation{}, "", err
	}
	defer func() { resultErr = errors.Join(resultErr, os.RemoveAll(scratch)) }()
	object := filepath.Join(scratch, "replay.o")
	args := slices.Concat(compiler[1:], c.Args)
	args[len(compiler)-1+output] = object
	flags, moduleDir, err := fortranReplayFlags(args, scratch)
	if err != nil {
		return fortranObservation{}, "", err
	}
	result, _, err := c.captureObject(ctx, compiler[:1], fortranObjectFlags(flags), object, scratch, nil)
	if err != nil {
		return fortranObservation{}, "", err
	}
	modules, err := observeFortranModules(ctx, scratch)
	return fortranObservation{Object: result, Modules: modules}, moduleDir, err
}

// cmd/go adds its temporary package directory to the include path. GNU
// Fortran warns if it has been removed. Recreate only the directories that
// the original command could see inside the session's private GOTMPDIR.
func fortranWorkDirs(workDir string, args []string) (_ []string, resultErr error) {
	root, err := safefs.OpenRoot(workDir)
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	var directories []string
	for i := 0; i < len(args); i++ {
		arg, include := strings.CutPrefix(args[i], "-I")
		if !include {
			continue
		}
		if arg == "" && i+1 < len(args) {
			i++
			arg = args[i]
		}
		if !filepath.IsAbs(arg) {
			continue
		}
		name, err := filepath.Rel(workDir, arg)
		if err != nil {
			return nil, err
		}
		if _, owned := goWorkPath(name); !owned {
			continue
		}
		info, err := root.Stat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if info.IsDir() {
			directories = append(directories, name)
		}
	}
	slices.Sort(directories)
	return slices.Compact(directories), nil
}

// Keep code and debug information while excluding the invocation string.
// GNU Fortran otherwise embeds the replay's private -J path in the object.
func fortranObjectFlags(args []string) []string {
	return append(slices.Clone(args), "-gno-record-gcc-switches", "-fno-record-gcc-switches")
}

// GNU Fortran searches the -J directory after the ordinary -I directories.
// Keep that input search path last and give the replay a private output dir.
func fortranReplayFlags(args []string, scratch string) ([]string, string, error) {
	flags := make([]string, 0, len(args)+4)
	var moduleDir string
	for i := 0; i < len(args); i++ {
		value, module := strings.CutPrefix(args[i], "-J")
		if !module {
			flags = append(flags, args[i])
			continue
		}
		if value == "" && i+1 < len(args) {
			i++
			value = args[i]
		}
		if moduleDir != "" || value == "" {
			return nil, "", errors.New("invalid GNU Fortran module directory")
		}
		moduleDir = value
	}
	if moduleDir != "" {
		flags = append(flags, "-I", moduleDir)
	} else {
		moduleDir = "."
	}
	return append(flags, "-J", scratch), moduleDir, nil
}

func observeFortranModules(ctx context.Context, directory string) (_ []fortranModule, resultErr error) {
	root, err := safefs.OpenRoot(directory)
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	const maxModuleOutputs = 256
	entries, readErr := dir.ReadDir(maxModuleOutputs + 1)
	if errors.Is(readErr, io.EOF) {
		readErr = nil
	}
	if err := errors.Join(readErr, dir.Close()); err != nil {
		return nil, err
	}
	if len(entries) > maxModuleOutputs {
		return nil, errors.New("too many Fortran module outputs")
	}
	var modules []fortranModule
	for _, entry := range entries {
		name := entry.Name()
		if filepath.Ext(name) != ".mod" && filepath.Ext(name) != ".smod" {
			continue
		}
		digest, _, err := watch.ProveFileDigest(ctx, filepath.Join(directory, name), maxCompilerInput)
		if err != nil {
			return nil, err
		}
		modules = append(modules, fortranModule{Name: name, Digest: digest})
	}
	slices.SortFunc(modules, func(a, b fortranModule) int { return cmp.Compare(a.Name, b.Name) })
	return modules, nil
}

func (c compilerCall) fortranModuleInputs(modules []fortranModule, directory string) ([]compilerFile, error) {
	if !filepath.IsAbs(directory) {
		directory = filepath.Join(c.Dir, directory)
	}
	files := make([]compilerFile, 0, len(modules))
	for _, module := range modules {
		ext := filepath.Ext(module.Name)
		if filepath.Base(module.Name) != module.Name || ext != ".mod" && ext != ".smod" {
			return nil, errors.New("invalid GNU Fortran module observation")
		}
		path := filepath.Join(directory, module.Name)
		physical, err := filepath.EvalSymlinks(path)
		if err != nil {
			return nil, err
		}
		files = append(files, compilerFile{Path: path, Physical: physical, Digest: module.Digest})
	}
	return files, nil
}
