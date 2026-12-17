package cgotools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/go-extras/goplsd/internal/safefs"
)

// GCC feeds the system assembler a private .s file for each C translation
// unit. GNU as can list its own inputs in addition to the preprocessor's.
// Use that evidence only for the native driver and its normal tool pair.
// A different driver, assembler search flags, raw assembly or an incomplete
// dependency file continues to require the complete object comparison.
var (
	systemGCC       = regexp.MustCompile("^/usr/bin/(x86_64|aarch64)-linux-gnu-gcc-[0-9]+$")
	gccTiming       = regexp.MustCompile("^[0-9]+[.][0-9]+$")
	simpleCFile     = regexp.MustCompile("^[A-Za-z0-9_.+-]+[.][cS]$")
	privateAssembly = regexp.MustCompile("^cc[A-Za-z0-9]{6}[.]s$")
)

func (c compilerCall) assemblerInput(workDir string) bool {
	if c.inlineOutput(workDir) < 0 && assemblyOutput(c.Args, workDir) < 0 {
		return false
	}
	return simpleCFile.MatchString(filepath.Base(c.source()))
}

func gccTarget(compiler []string) string {
	if runtime.GOOS != "linux" || len(compiler) != 1 {
		return ""
	}
	driver, err := filepath.EvalSymlinks(compiler[0])
	if err != nil || !systemGCC.MatchString(driver) {
		return ""
	}
	target, _, _ := strings.Cut(filepath.Base(driver), "-gcc-")
	return target
}

func (c compilerCall) systemAssembler(compiler []string, workDir string) bool {
	if !c.DriverPlan || len(c.DriverTools) != 2 || !c.assemblerInput(workDir) {
		return false
	}
	target := gccTarget(compiler)
	if target == "" {
		return false
	}
	hasAssembler, hasCompiler := false, false
	for _, tool := range c.DriverTools {
		hasAssembler = hasAssembler || tool.Physical == "/usr/bin/"+target+"-as"
		hasCompiler = hasCompiler || filepath.Base(tool.Physical) == "cc1" &&
			(strings.HasPrefix(tool.Physical, "/usr/lib/gcc/"+target+"/") || strings.HasPrefix(tool.Physical, "/usr/libexec/gcc/"+target+"/"))
	}
	if !hasAssembler || !hasCompiler {
		return false
	}
	for _, arg := range c.Args {
		if strings.HasPrefix(arg, "-Wa,") || strings.HasPrefix(arg, "-Xassembler") ||
			strings.HasPrefix(arg, "-B") || strings.HasPrefix(arg, "-specs") || strings.HasPrefix(arg, "--specs") ||
			strings.HasPrefix(arg, "-fplugin") || strings.HasPrefix(arg, "-time") || strings.HasPrefix(arg, "-wrapper") || strings.HasPrefix(arg, "@") || arg == "-pipe" {
			return false
		}
	}
	return c.assemblySourceCurrent(workDir)
}

// The assembler also records the source's basename from the .file directive.
// Do not confuse an actual read of a different file of that name with the
// debug reference. The source must already be bound by the C dependency
// proof or be a private preamble with no such file in the working directory.
func (c compilerCall) assemblySourceCurrent(workDir string) bool {
	path := filepath.Join(c.Dir, filepath.Base(c.source()))
	if c.preambleOutput(workDir) >= 0 {
		_, err := os.Lstat(path)
		return errors.Is(err, os.ErrNotExist)
	}
	if c.source() != path && c.source() != filepath.Base(path) {
		return false
	}
	return slices.ContainsFunc(c.Dependencies, func(f compilerFile) bool {
		return f.Path == path && f.Physical != ""
	}) || slices.ContainsFunc(c.Generated, func(f compilerWorkFile) bool {
		return filepath.Join(workDir, f.Name) == path
	})
}

func (c compilerCall) assemblerReport(ctx context.Context, scratch, output, workDir string, status int) bool {
	root, err := safefs.OpenRoot(scratch)
	if err != nil {
		return false
	}
	if status != 0 {
		// cmd/cgo probes types by deliberately compiling invalid C. GCC
		// logs every executed subprocess with -time=file, even on failure.
		// If cc1 alone ran, no assembler could have read an external file.
		data, _, err := safefs.ReadFile(ctx, root, "stages", 16<<10)
		return root.Close() == nil && err == nil && c.preambleOutput(workDir) >= 0 && compilerOnly(string(data))
	}
	data, _, err := safefs.ReadFile(ctx, root, "as.d", 16<<10)
	return root.Close() == nil && err == nil && c.assemblySourceCurrent(workDir) &&
		onlyAssemblySource(string(data), scratch, output, filepath.Base(c.source()))
}

func compilerOnly(stages string) bool {
	row, complete := strings.CutSuffix(stages, "\n")
	if !complete || strings.ContainsAny(row, "\r\n\x00") {
		return false
	}
	fields := strings.Fields(row)
	return len(fields) >= 4 && gccTiming.MatchString(fields[0]) && gccTiming.MatchString(fields[1]) &&
		fields[2] == "cc1" && fields[3] == "-quiet"
}

// Require the entire rule. Escaped names, a second target, a path through
// "..", .include and .incbin must never normalize into an accepted rule.
func onlyAssemblySource(data, scratch, output, source string) bool {
	body, ok := strings.CutPrefix(data, output+":")
	if !ok || !strings.HasSuffix(body, "\n") {
		return false
	}
	body = strings.ReplaceAll(strings.TrimSuffix(body, "\n"), "\\\n", " ")
	if strings.ContainsAny(body, "\n\\\r\t") {
		return false
	}
	words := strings.FieldsFunc(body, func(ch rune) bool { return ch == ' ' })
	if len(words) == 1 && strings.HasSuffix(source, ".S") {
		// Uppercase .S files need no .file directive.
		words = []string{source, words[0]}
	}
	if len(words) != 2 || words[0] != source {
		return false
	}
	name, ok := strings.CutPrefix(words[1], scratch+"/")
	return ok && privateAssembly.MatchString(name)
}
