package cgotools

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-extras/goplsd/internal/safefs"
)

func (c compilerCall) observeLinkDriver(ctx context.Context, config compilerConfig, flags []string, observation *compilerCall) error {
	observation.Args = c.Args
	observation.Environment = c.Environment
	paths, known, err := observation.driverPrograms(ctx, config.Command, flags)
	if err != nil || !known {
		observation.Args = nil
		observation.Environment = nil
		return err
	}
	observation.DriverPlan = true
	if err := observation.pinDriverTools(ctx, config.WorkDir, paths); err != nil {
		return err
	}
	// Check the replay form against the driver plan for the real link before
	// accepting a record that will outlive Go's generated object files.
	return observation.verifyLinkDriverPlan(ctx, config.Command, config.WorkDir)
}

func (c compilerCall) verifyLinkDriverPlan(ctx context.Context, compiler []string, workDir string) error {
	if !c.DriverPlan {
		return nil
	}
	output := cgoLinkOutput(c.Args, workDir)
	if output < 0 {
		return errors.New("invalid cgo link driver observation")
	}
	placeholder, err := os.CreateTemp(workDir, "goplsd-link-plan-*.o")
	if err != nil {
		return err
	}
	if err := placeholder.Close(); err != nil {
		return errors.Join(err, os.Remove(placeholder.Name()))
	}
	flags := append(slices.Clone(c.Args), "-###")
	flags[output] = placeholder.Name() + ".out"
	// Go passes its generated objects immediately after the output, before
	// external objects or linker flags. These empty files are used only by
	// the dry run to spell the same input kind after Go removes its scratch.
	for i := output + 1; i < len(c.Args); i++ {
		rel, err := filepath.Rel(workDir, c.Args[i])
		if _, owned := goWorkPath(rel); err != nil || !owned || filepath.Ext(rel) != ".o" {
			break
		}
		flags[i] = placeholder.Name()
	}
	return errors.Join(c.verifyDriverArguments(ctx, compiler, flags), os.Remove(placeholder.Name()))
}

// Linker dependency reports can omit the plugin loaded by the linker and
// the LTO wrapper it runs. The driver reports their paths even without -flto.
// Other plugin options include temporary output paths that vary on every run.
func linkDriverPlugins(dir, args string) ([]string, error) {
	var paths []string
	for args != "" {
		word, rest, err := driverWord(args)
		if err != nil {
			return nil, err
		}
		args = rest
		option, value, joined := strings.Cut(word, "=")
		switch option {
		case "-plugin", "--plugin", "-lto_library", "-plugin-opt", "--plugin-opt":
			if !joined {
				value, args, err = driverWord(args)
				if err != nil {
					return nil, err
				}
			}
			if strings.HasSuffix(option, "-opt") && (!filepath.IsAbs(value) || filepath.Base(value) != "lto-wrapper") {
				continue
			}
			if strings.ContainsRune(value, filepath.Separator) {
				paths = append(paths, linkPath(dir, value))
			}
		}
	}
	return paths, nil
}

// GCC's dry run names collect2, which resolves the actual link program
// internally. Ask the same driver to report that program and stop at its
// version. A separate output protects Go's object even if the driver fails.
func (c compilerCall) collect2Linker(ctx context.Context, compiler, dryRun []string) (_ string, resultErr error) {
	out := slices.Index(dryRun, "-o") + 1
	if out == 0 || out >= len(dryRun)-1 || !filepath.IsAbs(dryRun[out]) {
		return "", errors.New("invalid cgo linker version arguments")
	}
	output, err := os.CreateTemp(filepath.Dir(dryRun[out]), "goplsd-collect2-*.o")
	if err != nil {
		return "", err
	}
	defer func() { resultErr = errors.Join(resultErr, os.Remove(output.Name())) }()
	if err := output.Close(); err != nil {
		return "", err
	}
	flags := slices.Clone(dryRun[:len(dryRun)-1])
	flags[out] = output.Name()
	flags = append([]string{"-Xlinker", "-debug", "-Xlinker", "--version"}, flags...)

	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	cmd := c.command(ctx, compiler, flags)
	cmd.Env = append(slices.Clone(cmd.Env), "LC_ALL=C")
	trace := &limitedOutput{cancel: cancel, limit: maxDependencies}
	cmd.Stdout, cmd.Stderr = io.Discard, trace
	runErr := cmd.Run()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(trace.buffer.String(), "\n") {
		label, value, ok := strings.Cut(line, "=")
		if ok && strings.TrimSpace(label) == "ld_file_name" {
			name := strings.TrimSpace(value)
			if name == "not found" {
				return "", nil
			}
			if path := c.resolveDriverProgram(name); path != "" {
				return path, nil
			}
			return "", safefs.ErrChanged
		}
	}
	return "", errors.Join(errors.New("GCC did not report the linker"), runErr)
}
