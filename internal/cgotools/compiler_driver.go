package cgotools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/go-extras/goplsd/internal/safefs"
)

const maxDriverToolRecord = 8 << 10

// observeDriverTools records the executables the compiler driver plans to use,
// including an assembler chosen by -B and the compiler behind a system shim.
func (c *compilerCall) observeDriverTools(ctx context.Context, config compilerConfig) (resultErr error) {
	if !observesAssembly() || config.WorkDir == "" {
		return nil
	}
	paths, observed, err := c.driverPrograms(ctx, config.Command, c.driverCompileFlags(c.source()))
	c.DriverPlan = observed
	if err != nil || len(paths) == 0 {
		return err
	}
	return c.pinDriverTools(ctx, config.WorkDir, paths)
}

func (c *compilerCall) pinDriverTools(ctx context.Context, workDir string, paths []string) (resultErr error) {
	if len(paths) == 0 {
		return nil
	}
	dir := filepath.Join(workDir, "driver-tools")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	root, err := safefs.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	for _, path := range paths {
		file, err := observeDriverFile(ctx, root, path)
		if err != nil {
			return err
		}
		c.DriverTools = append(c.DriverTools, file)
	}
	return nil
}

// The separate cache avoids hashing large compiler executables from every
// compiler adapter process. The proof must still match before it is reused.
func observeDriverFile(ctx context.Context, root *os.Root, path string) (compilerFile, error) {
	key := sha256.Sum256([]byte(path))
	name := hex.EncodeToString(key[:]) + ".json"
	var saved compilerFile
	data, _, err := safefs.ReadFile(ctx, root, name, maxDriverToolRecord)
	if err == nil && json.Unmarshal(data, &saved) == nil && saved.Path == path && saved.Tool && saved.current(ctx) {
		return saved, nil
	}
	file, err := (compilerFile{Path: path, Tool: true}).observe(ctx)
	if err != nil {
		return compilerFile{}, err
	}
	data, err = json.Marshal(file)
	if err != nil {
		return compilerFile{}, err
	}
	return file, writeJournalRecord(root, name, data)
}

func (c compilerCall) confirmDriverTools(ctx context.Context, compiler []string) bool {
	return c.verifyDriverPlan(ctx, compiler, c.source()) == nil && c.driverToolsCurrent(ctx)
}

func (c compilerCall) driverToolsCurrent(ctx context.Context) bool {
	for _, file := range c.DriverTools {
		if !file.current(ctx) {
			return false
		}
	}
	return true
}

func (c compilerCall) verifyDriverPlan(ctx context.Context, compiler []string, source string) error {
	if !c.DriverPlan {
		return nil
	}
	return c.verifyDriverArguments(ctx, compiler, c.driverCompileFlags(source))
}

func (c compilerCall) verifyDriverArguments(ctx context.Context, compiler, flags []string) error {
	if !c.DriverPlan {
		return nil
	}
	paths, observed, err := c.driverPrograms(ctx, compiler, flags)
	if err != nil {
		return err
	}
	if !observed || len(paths) != len(c.DriverTools) {
		return safefs.ErrChanged
	}
	for i, path := range paths {
		if path != c.DriverTools[i].Path {
			return safefs.ErrChanged
		}
	}
	return nil
}

func (c compilerCall) driverCompileFlags(source string) []string {
	return append(slices.Clone(c.Args[:len(c.Args)-1]), "-###", source)
}

func (c compilerCall) driverPrograms(ctx context.Context, compiler, flags []string) ([]string, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	cmd := c.command(ctx, compiler, flags)
	log := &limitedOutput{cancel: cancel, limit: maxDependencies}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(c.Input), io.Discard, log
	err := cmd.Run()
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	if err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() >= 0 {
			return nil, false, nil
		}
		return nil, false, err
	}
	trace := log.buffer.Bytes()
	if !bytes.Contains(trace, []byte("clang version ")) && !bytes.Contains(trace, []byte("gcc version ")) {
		return nil, false, nil
	}
	var paths []string
	for line := range strings.SplitSeq(string(trace), "\n") {
		if line == "" || line[0] != ' ' && line[0] != '\t' {
			continue
		}
		command, args, err := driverWord(strings.TrimSpace(line))
		if err != nil || command == "" {
			continue
		}
		if found := c.resolveDriverProgram(command); found != "" {
			paths = append(paths, found)
			if c.Link {
				plugins, err := linkDriverPlugins(c.Dir, args)
				if err != nil {
					return nil, false, err
				}
				paths = append(paths, plugins...)
			}
		}
	}
	if c.Link && bytes.Contains(trace, []byte("gcc version ")) && slices.ContainsFunc(paths, func(path string) bool {
		return filepath.Base(path) == "collect2"
	}) {
		linker, err := c.collect2Linker(ctx, compiler, flags)
		if err != nil {
			return nil, false, err
		}
		if linker != "" {
			paths = append(paths, linker)
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths), true, nil
}

// GCC quotes arguments as needed in its dry run. Clang quotes every
// argument. Read one word without interpreting shell syntax.
func driverWord(line string) (word, rest string, err error) {
	if strings.HasPrefix(line, "\"") {
		prefix, err := strconv.QuotedPrefix(line)
		if err != nil {
			return "", "", err
		}
		word, err = strconv.Unquote(prefix)
		return word, strings.TrimLeft(line[len(prefix):], " \t"), err
	}
	if end := strings.IndexAny(line, " \t"); end >= 0 {
		return line[:end], strings.TrimLeft(line[end:], " \t"), nil
	}
	return line, "", nil
}

func (c compilerCall) resolveDriverProgram(name string) string {
	resolve := func(path string) string {
		if !filepath.IsAbs(path) {
			path = filepath.Join(c.Dir, path)
		}
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return path
		}
		return ""
	}
	if strings.ContainsRune(name, filepath.Separator) {
		return resolve(name)
	}
	for _, entry := range slices.Backward(c.Environment) {
		if path, ok := strings.CutPrefix(entry, "PATH="); ok {
			for _, dir := range filepath.SplitList(path) {
				if path := resolve(filepath.Join(dir, name)); path != "" {
					return path
				}
			}
			return ""
		}
	}
	return ""
}
