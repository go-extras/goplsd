package cgotools

import (
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/go-extras/goplsd/internal/safefs"
)

type linkFormat uint8

const (
	linkUnobserved linkFormat = iota
	linkApple
	linkGNU
)

func hostLinkFormat() linkFormat { return linkFormatFor(os.Getenv("GOOS")) }

// RecordsLinks reports whether the journal of a build for an operating system
// also names the files that a cgo link has read. The records of the other tools
// are complete on each system.
func RecordsLinks(target string) bool { return linkFormatFor(target) != linkUnobserved }

func linkFormatFor(target string) linkFormat {
	if target != "" && target != runtime.GOOS {
		return linkUnobserved
	}
	switch runtime.GOOS {
	case "darwin":
		return linkApple
	case "linux":
		return linkGNU
	default:
		return linkUnobserved
	}
}

// Go links _cgo_.o to discover dynamic imports from local objects and
// libraries. It can reuse those imports even when a library changes.
func cgoLinkOutput(args []string, workDir string) int {
	if workDir == "" {
		return -1
	}
	for i := 1; i < len(args); i++ {
		if args[i-1] != "-o" || filepath.Base(args[i]) != "_cgo_.o" || !filepath.IsAbs(args[i]) {
			continue
		}
		relative, err := filepath.Rel(workDir, args[i])
		if _, ok := goWorkPath(relative); err == nil && ok {
			return i
		}
	}
	return -1
}

// runObservedLink observes inputs before the real link, then confirms that
// the link used those inputs. Warm checks revalidate tool and input identity.
func (c compilerCall) runObservedLink(ctx context.Context, config compilerConfig, format linkFormat, output int, stdout, stderr io.Writer) (exit int) {
	observation := compilerCall{Dir: c.Dir, Link: true}
	defer func() {
		if err := compilerJournal.record(config.Directory, observation); err != nil {
			exit = compilerFailure(stderr)
		}
	}()
	driverFlags := append(slices.Clone(c.Args), "-###")
	if err := c.observeLinkDriver(ctx, config, driverFlags, &observation); err != nil {
		return compilerFailure(stderr)
	}
	driverCurrent := func() bool {
		return observation.verifyDriverArguments(ctx, config.Command, driverFlags) == nil &&
			observation.driverToolsCurrent(ctx)
	}
	linkArgs := slices.Concat(config.Command[1:], c.Args)
	search, err := linkSearchRoots(c.Dir, linkArgs)
	if err != nil {
		return compilerFailure(stderr)
	}
	scratch, err := os.MkdirTemp(filepath.Dir(config.Directory), "cgo-link-")
	if err != nil {
		return compilerFailure(stderr)
	}
	//nolint:errcheck // The owning cache also removes any remaining scratch files.
	defer os.RemoveAll(scratch)
	probe, err := os.CreateTemp(filepath.Dir(c.Args[output]), "goplsd-cgo-link-*.o")
	if err != nil {
		return compilerFailure(stderr)
	}
	//nolint:errcheck // Go owns and removes this work directory.
	defer os.Remove(probe.Name())
	if err := probe.Close(); err != nil {
		return compilerFailure(stderr)
	}
	probeInfo := filepath.Join(scratch, "probe")
	flags := format.infoFlags(c.Args, probeInfo)
	flags[output] = probe.Name()
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	cmd := c.command(probeCtx, config.Command, flags)
	var trace *limitedOutput
	if format == linkGNU {
		cmd.Args = append(cmd.Args, "-Xlinker", "--verbose")
		cmd.Env = append(cmd.Environ(), "LC_ALL=C")
		trace = &limitedOutput{cancel: cancel, limit: 1 << 20}
		cmd.Stdout = trace
	}
	probeErr := cmd.Run()
	var candidates []string
	gnu := false
	if probeCtx.Err() != nil {
		return compilerFailure(stderr)
	}
	if trace != nil {
		candidates, gnu, err = gnuSearchPaths(c.Dir, config.WorkDir, trace.buffer.Bytes(), probeErr != nil)
		if err != nil {
			return compilerFailure(stderr)
		}
	}
	cancel()

	if probeErr != nil || format == linkGNU && !gnu {
		fallback, err := explicitLinkCandidates(linkArgs, search)
		if err != nil {
			return compilerFailure(stderr)
		}
		observation.Dependencies, err = format.observeFiles(ctx, nil, append(candidates, fallback...))
		if err != nil {
			return compilerFailure(stderr)
		}
		status := compilerExit(c.command(ctx, config.Command, c.Args), nil, stdout, stderr)
		// The fallback can preserve a link failure. A successful link
		// needs a report of the libraries it actually selected, including
		// inputs found through implicit search directories.
		observation.Confirmed = status != 0 && driverCurrent() && linkInputsCurrent(ctx, observation.Dependencies)
		if !observation.Confirmed {
			return compilerFailure(stderr)
		}
		return status
	}
	expected, err := c.readLinkInfo(ctx, format, config.WorkDir, probeInfo, probe.Name())
	if err != nil {
		return compilerFailure(stderr)
	}
	seen := maps.Clone(expected)
	for path, present := range search {
		if !present {
			seen[path] = false // Apple ld omits an entire missing directory.
		}
	}
	observation.Dependencies, err = format.observeFiles(ctx, seen, candidates)
	if err != nil {
		return compilerFailure(stderr)
	}
	actualInfo := filepath.Join(scratch, "actual")
	status := compilerExit(c.command(ctx, config.Command, format.infoFlags(c.Args, actualInfo)), nil, stdout, stderr)
	actual, err := c.readLinkInfo(ctx, format, config.WorkDir, actualInfo, c.Args[output])
	currentSearch, searchErr := linkSearchRoots(c.Dir, linkArgs)
	observation.Confirmed = status == 0 && err == nil && searchErr == nil && maps.Equal(expected, actual) && maps.Equal(search, currentSearch) &&
		driverCurrent() && linkInputsCurrent(ctx, observation.Dependencies)
	if !observation.Confirmed {
		return compilerFailure(stderr)
	}
	return status
}

// The linker distinguishes selected inputs and missing search attempts.
// A GNU attempt can fail even when the file exists, for example when it
// contains another architecture. Observe such candidates without assuming
// their presence, and verify whether their binding changes later.
func (format linkFormat) observeFiles(ctx context.Context, expected map[string]bool, candidates []string) ([]compilerFile, error) {
	paths := append(slices.Collect(maps.Keys(expected)), candidates...)
	slices.Sort(paths)
	paths = slices.Compact(paths)
	files := make([]compilerFile, 0, len(paths))
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		present, known := expected[path]
		file := compilerFile{Path: path}
		if present || !file.stillBound() {
			observed, err := observeCompilerFile(ctx, path)
			if err != nil {
				return nil, err
			}
			file = observed
		}
		if known && present != (file.Physical != "") {
			return nil, safefs.ErrChanged
		}
		files = append(files, file)
	}
	if format == linkGNU {
		return observeThinArchives(ctx, files)
	}
	return files, nil
}

func linkInputsCurrent(ctx context.Context, files []compilerFile) bool {
	return ctx.Err() == nil && !slices.ContainsFunc(files, func(f compilerFile) bool { return !f.current(ctx) })
}

func explicitLinkCandidates(args []string, search map[string]bool) ([]string, error) {
	options := linkerOptions(args)
	var names []string
	for i := 0; i < len(options); i++ {
		if name, ok := strings.CutPrefix(options[i], "-l"); ok {
			if name == "" && i+1 < len(options) {
				i++
				name = options[i]
			}
			if filepath.IsLocal(name) && filepath.Base(name) == name {
				for _, ext := range []string{".dylib", ".so", ".tbd", ".a"} {
					names = append(names, "lib"+name+ext)
				}
			}
		} else if options[i] == "-framework" && i+1 < len(options) {
			i++
			name := options[i]
			if filepath.IsLocal(name) && filepath.Base(name) == name {
				framework := name + ".framework"
				names = append(names, filepath.Join(framework, name), filepath.Join(framework, name+".tbd"))
			}
		}
	}
	slices.Sort(names)
	names = slices.Compact(names)
	var paths []string
	var size int
	for _, dir := range slices.Sorted(maps.Keys(search)) {
		for _, name := range names {
			path := linkPath(dir, name)
			size += len(path)
			if len(paths) >= 1024 || size > maxDependencies {
				return nil, errors.New("too many cgo linker candidates")
			}
			paths = append(paths, path)
		}
	}
	return paths, nil
}

func (format linkFormat) infoFlags(args []string, output string) []string {
	flag := "-dependency_info"
	if format == linkGNU {
		flag = "--dependency-file"
	}
	return append(slices.Clone(args), "-Xlinker", flag, "-Xlinker", output)
}

func (c compilerCall) readLinkInfo(ctx context.Context, format linkFormat, workDir, path, output string) (_ map[string]bool, resultErr error) {
	root, err := safefs.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	data, _, err := safefs.ReadFile(ctx, root, filepath.Base(path), maxDependencies)
	if err != nil {
		return nil, err
	}
	if format == linkGNU {
		return parseGNULinkInfo(c.Dir, workDir, output, data)
	}
	return parseLinkInfo(c.Dir, workDir, data)
}

func privateLinkInput(workDir, path string) bool {
	if workDir == "" || filepath.Clean(path) != path {
		return false
	}
	relative, err := filepath.Rel(workDir, path)
	if err != nil {
		return false
	}
	_, generated := goWorkPath(relative)
	return generated
}

func linkPath(dir, value string) string {
	if filepath.IsAbs(value) {
		return value
	}
	// Cleaning before resolving a symlink can change where a following
	// parent component goes. Preserve the path the linker opened.
	return dir + string(filepath.Separator) + value
}

func linkerOptions(args []string) []string {
	var options []string
	for _, arg := range args {
		if value, ok := strings.CutPrefix(arg, "-Wl,"); ok {
			options = append(options, strings.Split(value, ",")...)
		} else if arg != "-Xlinker" {
			options = append(options, arg)
		}
	}
	return options
}

func linkSearchRoots(dir string, args []string) (map[string]bool, error) {
	options := linkerOptions(args)
	paths := make(map[string]bool)
	for i := 0; i < len(options); i++ {
		arg := options[i]
		if len(arg) < 2 || arg[0] != '-' || arg[1] != 'L' && arg[1] != 'F' {
			continue
		}
		value := arg[2:]
		if value == "" && i+1 < len(options) {
			i++
			value = options[i]
		}
		if value == "" {
			continue
		}
		path := linkPath(dir, value)
		_, err := os.Stat(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		paths[path] = err == nil
	}
	return paths, nil
}
