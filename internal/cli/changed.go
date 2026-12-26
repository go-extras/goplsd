package cli

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"go/token"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/safefs"
	"github.com/go-extras/goplsd/internal/sourceview"
	"github.com/go-extras/goplsd/internal/version"
)

const (
	changedFlag = "changed"

	maxChangedFiles  = 3000
	maxChangedFile   = 16 << 20
	maxChangedAll    = 128 << 20 // bytes of all files in one version
	maxChangedText   = 28 << 10  // Claude Code shows 30,000 characters.
	maxChangedList   = 9 << 10   // if other answers come after the list
	maxChangedNames  = 200       // bytes for the files without a declaration that changed
	maxChangedAsked  = 20        // queries of go_query
	maxChangedCalls  = 40        // answers of go_query
	maxChangedUses   = 10        // symbols in one question about their uses
	changedSourceCut = "Left out, because the answer is long: the source of %d more declarations. Add a path to the command.\n"
)

// changedSet is the difference between two versions of a repository.
type changedSet struct {
	root     string
	from     string // the commit of the revision
	base     string // the commit that both versions have in common
	end      string // the commit, or "" for the files on the disk
	packages []sourceview.PackageChange
	others   []string // files that Go does not build
	skipped  []string // Go files that are too large or not regular
	after    []sourceview.FileVersion
}

// runChanged answers "query --changed". Git runs in this process, as in the
// shell of the user, so the list needs no service.
func runChanged(ctx context.Context, opt queryOptions, stdout, stderr io.Writer, build version.Info) int {
	set, err := changesSince(ctx, opt.dir, opt.changed, opt.paths)
	if err != nil {
		return fail(stderr, err, exitFailure)
	}
	shows := slices.DeleteFunc(slices.Clone(opt.shows), func(show string) bool { return show == "source" })
	if set.end != "" && len(shows) != 0 {
		_, end := revisionsOf(opt.changed)
		return fail(stderr, fmt.Errorf("only the list and --source work without the files of %s; for the other answers, use the command in a worktree of it", end), exitFailure)
	}
	room, source := maxChangedText, slices.Contains(opt.shows, "source")
	queries, left := set.queries(shows, opt.tests)
	list := room
	if source || len(queries) != 0 {
		list = maxChangedList
	}
	text, cut := set.list(opt, list)
	room -= len(text)
	if source {
		if len(queries) != 0 {
			room /= 2
		}
		code, cutCode := set.source(room)
		text, cut = text+code, cut || cutCode
		room = maxChangedText - len(text)
	}
	if len(queries) != 0 {
		answer, answered, cutAnswer, err := ask(ctx, opt, queries, build)
		if err != nil {
			if code := write(stdout, stderr, text); code != exitOK {
				return code
			}
			return fail(stderr, withoutService(err), exitFailure)
		}
		left += set.editedSince(ctx)
		answer, shortened := cutLines(answer, room-len(left))
		text += "\n" + answer + "\n" + left
		cut = cut || cutAnswer || shortened
		if !answered {
			return max(write(stdout, stderr, text), exitFailure)
		}
	}
	if code := write(stdout, stderr, text); code != exitOK || !cut {
		return code
	}
	return write(stderr, stderr, "goplsd: The answer is long, so a part of it is cut. Add a path to the command.\n")
}

// cutLines returns the lines that fit.
func cutLines(text string, room int) (string, bool) {
	const note = "\nThe rest is cut, because the answer is long. Add a path to the command."
	if len(text) <= room {
		return text, false
	}
	text = text[:max(0, room-len(note))]
	return text[:max(0, strings.LastIndexByte(text, '\n'))] + note, true
}

// revisionsOf understands the forms of git diff for a branch: "A", "A..B" and
// "A...B". The end is "" for the files on the disk.
func revisionsOf(text string) (from, end string) {
	from, end, isRange := strings.Cut(text, "..")
	if end = strings.TrimPrefix(end, "."); end == "HEAD" {
		end = ""
	}
	if isRange && from == "" {
		from = "HEAD"
	}
	return from, end
}

type gitDir string

func (dir gitDir) run(ctx context.Context, stdin io.Reader, arguments ...string) ([]byte, error) {
	git, err := exec.LookPath("git")
	if err != nil {
		return nil, errors.New("--changed needs git, and it is not in PATH")
	}
	// #nosec G204 -- The commands only read. The user passes the revision and the paths, and no shell sees them.
	command := exec.CommandContext(ctx, git, append([]string{"-C", string(dir), "-c", "diff.relative=false"}, arguments...)...)
	command.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C")
	command.WaitDelay = time.Second
	command.Stdin = stdin
	output, err := command.Output()
	if failed, ok := errors.AsType[*exec.ExitError](err); ok {
		if text := strings.TrimSpace(string(failed.Stderr)); text != "" {
			return nil, fmt.Errorf("git: %s", text)
		}
	}
	return output, err
}

func (dir gitDir) line(ctx context.Context, arguments ...string) (string, error) {
	output, err := dir.run(ctx, nil, arguments...)
	return strings.TrimRight(string(output), "\r\n"), err
}

func (dir gitDir) commit(ctx context.Context, revision string) (string, error) {
	commit, err := dir.line(ctx, "rev-parse", "--verify", "--quiet", "--end-of-options", revision+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("git knows no revision %q", revision)
	}
	return commit, nil
}

// changesSince compares the end of a range with the last commit that both have
// in common. If the end is checked out, the changes on the disk count, too.
func changesSince(ctx context.Context, dir, revisions string, paths []string) (set changedSet, err error) {
	git := gitDir(dir)
	top, err := git.line(ctx, "rev-parse", "--show-toplevel")
	if err != nil {
		return set, err
	}
	if set.root, err = project.CanonicalPath(filepath.FromSlash(top)); err != nil {
		return set, err
	}
	from, end := revisionsOf(revisions)
	if set.from, err = git.commit(ctx, from); err != nil {
		return set, err
	}
	head := "HEAD"
	if end != "" {
		if set.end, err = git.commit(ctx, end); err != nil {
			return set, err
		}
		head = set.end
		if current, err := git.commit(ctx, "HEAD"); err == nil && current == set.end {
			set.end = ""
		}
	}
	// Without a common commit, as in a shallow clone, it is the revision itself.
	if set.base, err = git.line(ctx, "merge-base", set.from, head); err != nil || set.base == "" {
		set.base = set.from
	}
	files, err := git.changed(ctx, set.base, set.end, paths)
	if err != nil {
		return set, err
	}
	names := slices.Sorted(maps.Keys(files))
	set.others = slices.DeleteFunc(slices.Clone(names), builtByGo)
	names = slices.DeleteFunc(names, func(name string) bool { return !builtByGo(name) })
	if len(names) > maxChangedFiles {
		return set, fmt.Errorf("%d Go files have changed since %s, and the limit is %d; add a path", len(names), shortCommit(set.base), maxChangedFiles)
	}
	in := func(one func(versions) bool) []string {
		return slices.DeleteFunc(slices.Clone(names), func(name string) bool { return !one(files[name]) })
	}
	before, skipped, err := git.contents(ctx, set.base, in(func(v versions) bool { return v.before }))
	if err != nil {
		return set, err
	}
	names = in(func(v versions) bool { return v.after })
	var more []string
	if set.end != "" {
		set.after, more, err = git.contents(ctx, set.end, names)
	} else {
		set.after, more, err = readVersions(ctx, set.root, names)
	}
	if err != nil {
		return set, err
	}
	// With one version only, all of the file would look new or removed.
	skipped = append(skipped, more...)
	slices.Sort(skipped)
	set.skipped = slices.Compact(skipped)
	unknown := func(file sourceview.FileVersion) bool {
		_, found := slices.BinarySearch(set.skipped, file.Path)
		return found
	}
	set.after = slices.DeleteFunc(set.after, unknown)
	set.packages = sourceview.Compare(slices.DeleteFunc(before, unknown), set.after)
	return set, nil
}

// editedSince returns a note if a file on the disk is not what the list is
// about. The service answers about the present files.
func (s changedSet) editedSince(ctx context.Context) string {
	if s.end != "" {
		return ""
	}
	names := make([]string, len(s.after))
	content := make(map[string][]byte, len(s.after))
	for i, file := range s.after {
		names[i], content[file.Path] = file.Path, file.Content
	}
	now, _, err := readVersions(ctx, s.root, names)
	if err != nil {
		return ""
	}
	for _, file := range now {
		if bytes.Equal(content[file.Path], file.Content) {
			delete(content, file.Path)
		}
	}
	if len(content) == 0 {
		return ""
	}
	return "\nThese files have changed while the command ran, so the list can be about an older version than the other answers: " + someNames(slices.Sorted(maps.Keys(content)), false) + ". Repeat the command.\n"
}

func tooMuch() error {
	return fmt.Errorf("the changed Go files have more than %d MB; add a path", maxChangedAll>>20)
}

// readVersions reads files on the disk. It skips those that it cannot read, such
// as links and large files. A file that is gone is in neither list.
func readVersions(ctx context.Context, directory string, names []string) (files []sourceview.FileVersion, skipped []string, err error) {
	root, err := safefs.OpenRoot(directory)
	if err != nil {
		return nil, nil, err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	size := 0
	for _, name := range names {
		content, _, err := safefs.ReadFile(ctx, root, filepath.FromSlash(name), maxChangedFile)
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		switch {
		case err == nil:
			files = append(files, sourceview.FileVersion{Path: name, Content: content})
		case !errors.Is(err, os.ErrNotExist):
			skipped = append(skipped, name)
		}
		if size += len(content); size > maxChangedAll {
			return nil, nil, tooMuch()
		}
	}
	return files, skipped, nil
}

func shortCommit(commit string) string { return commit[:min(12, len(commit))] }

// builtByGo reports whether the go command looks at a file at all.
func builtByGo(name string) bool {
	if path.Ext(name) != ".go" || strings.ContainsRune(name, '\n') {
		return false
	}
	return !slices.ContainsFunc(strings.Split(name, "/"), func(part string) bool {
		return part == "testdata" || part == "vendor" || strings.HasPrefix(part, "_") || strings.HasPrefix(part, ".")
	})
}

// versions says which versions of the project have a file.
type versions struct{ before, after bool }

// changed returns the files that differ between two commits. Without an end, it
// compares the files on the disk, with those that Git does not know yet.
func (dir gitDir) changed(ctx context.Context, base, end string, paths []string) (map[string]versions, error) {
	limits := []string{":/"} // the complete repository
	if len(paths) != 0 {
		limits = nil
		for _, limit := range paths {
			// In the Go command, ./... is all below a directory. In Git, the directory is.
			if limit = strings.TrimSuffix(limit, "..."); limit != "/" {
				limit = strings.TrimSuffix(limit, "/")
			}
			limits = append(limits, cmp.Or(limit, "."))
		}
	}
	arguments := []string{"diff", "--name-status", "-z", "--no-renames", "--no-ext-diff", "--ignore-submodules=dirty", base}
	if end != "" {
		arguments = append(arguments, end)
	}
	output, err := dir.run(ctx, nil, append(append(arguments, "--"), limits...)...)
	if err != nil {
		return nil, err
	}
	files := make(map[string]versions)
	fields := strings.Split(strings.TrimSuffix(string(output), "\x00"), "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		found := files[fields[i+1]]
		files[fields[i+1]] = versions{before: found.before || fields[i] != "A", after: found.after || fields[i] != "D"}
	}
	if end != "" {
		return files, nil
	}
	if output, err = dir.run(ctx, nil, append([]string{"ls-files", "--others", "--exclude-standard", "--full-name", "-z", "--"}, limits...)...); err != nil {
		return nil, err
	}
	for name := range strings.SplitSeq(string(output), "\x00") {
		if name != "" && !strings.HasSuffix(name, "/") { // Another repository has a slash.
			files[name] = versions{before: files[name].before, after: true}
		}
	}
	return files, nil
}

// contents returns files of a commit, except those that are too large.
func (dir gitDir) contents(ctx context.Context, commit string, names []string) (files []sourceview.FileVersion, skipped []string, err error) {
	if len(names) == 0 {
		return nil, nil, nil
	}
	var input strings.Builder
	for _, name := range names {
		input.WriteString(commit + ":" + name + "\n")
	}
	// The sizes come first, because Git writes all files at once.
	output, err := dir.run(ctx, strings.NewReader(input.String()), "cat-file", "--batch-check")
	if err != nil {
		return nil, nil, err
	}
	input.Reset()
	sizes, all := make([]int, 0, len(names)), 0
	reader := bufio.NewReader(bytes.NewReader(output))
	for _, name := range names {
		// It is "<hash> blob <size>", or "<name> missing".
		header, err := reader.ReadString('\n')
		if err != nil {
			return nil, nil, fmt.Errorf("git cat-file has no answer for %s: %w", name, err)
		}
		fields := strings.Fields(header)
		size, err := strconv.Atoi(fields[len(fields)-1])
		switch {
		case err != nil:
			continue
		case len(fields) != 3 || fields[1] != "blob" || size > maxChangedFile:
			skipped = append(skipped, name)
			continue
		}
		if all += size; all > maxChangedAll {
			return nil, nil, tooMuch()
		}
		input.WriteString(fields[0] + "\n")
		files, sizes = append(files, sourceview.FileVersion{Path: name}), append(sizes, size)
	}
	if output, err = dir.run(ctx, strings.NewReader(input.String()), "cat-file", "--batch"); err != nil {
		return nil, nil, err
	}
	for i, size := range sizes {
		start := bytes.IndexByte(output, '\n') + 1 // after the same line as above
		if start == 0 || start+size >= len(output) {
			return nil, nil, fmt.Errorf("git cat-file has no content for %s", files[i].Path)
		}
		files[i].Content, output = output[start:start+size], output[start+size+1:]
	}
	return files, skipped, nil
}

var changeWords = map[sourceview.ChangeKind]string{
	sourceview.Added: "new", sourceview.Changed: "changed", sourceview.Commented: "comments", sourceview.Removed: "removed",
}

// list writes the declarations by package.
func (s changedSet) list(opt queryOptions, room int) (string, bool) {
	where := ""
	if len(opt.paths) != 0 {
		where = ", in " + strings.Join(opt.paths, " ")
	}
	named := func(revision, commit string) string {
		if commit = shortCommit(commit); revision == commit {
			return commit
		}
		return revision + " (" + commit + ")"
	}
	from, end := revisionsOf(opt.changed)
	since := named(from, s.base)
	if s.base != s.from {
		since = shortCommit(s.base) + ", the last commit in common with " + from
	}
	until := ", with the changes that are not committed"
	if s.end != "" {
		since, until = since+", up to "+named(end, s.end), ""
	}
	if len(s.packages)+len(s.others)+len(s.skipped) == 0 {
		return fmt.Sprintf("No file has changed since %s%s.\n", since, where), false
	}
	var text strings.Builder
	fmt.Fprintf(&text, "Go declarations that have changed since %s%s%s\nPaths are relative to %s\n", since, where, until, filepath.ToSlash(s.root))
	if len(s.packages) == 0 {
		text.WriteString("\nnone\n")
	}
	// A package that does not fit still has a line with numbers.
	short := make([]string, len(s.packages))
	reserved := 0
	for i, pkg := range s.packages {
		short[i] = "\n" + packageTitle(pkg) + ": " + cmp.Or(counted(pkg.Changes), "only imports, comments or moved declarations") + "\n"
		reserved += len(short[i])
	}
	cut, hidden := false, 0
	for i, pkg := range s.packages {
		reserved -= len(short[i])
		left := room - min(reserved, room/2)
		details, complete := packageChanges(pkg, left-text.Len()-1)
		switch {
		case details != "" && (complete || !cut): // Only one is shown in part.
			text.WriteString("\n" + details)
			cut = cut || !complete
		case hidden == 0 && text.Len()+len(short[i]) <= room:
			text.WriteString(short[i])
			cut = true
		default:
			hidden++
		}
	}
	if hidden != 0 {
		fmt.Fprintf(&text, "\nPackages left out, because the answer is long: %d\n", hidden)
	}
	if len(s.others) != 0 {
		text.WriteString("\nOther files: " + someNames(s.others, false) + "\n")
	}
	if len(s.skipped) != 0 {
		fmt.Fprintf(&text, "\nNot compared, because they are not regular files or larger than %d MB: %s\n", maxChangedFile>>20, someNames(s.skipped, false))
	}
	return text.String(), cut || hidden != 0
}

// joined puts new constants and variables that follow each other into one line.
// It also returns how many changes each line stands for.
func joined(changes []sourceview.Change) (all []sourceview.Change, counts []int) {
	for _, change := range changes {
		if change.Kind == sourceview.Added && (change.Token == token.CONST || change.Token == token.VAR) && len(all) != 0 {
			if last := &all[len(all)-1]; last.Kind == change.Kind && last.Token == change.Token && last.File == change.File && change.First == last.Last+1 {
				last.Names = slices.Concat(last.Names, change.Names)
				last.Last, last.Head = change.Last, change.Token.String()+" "+someNames(last.Names, false)
				counts[len(counts)-1]++
				continue
			}
		}
		all, counts = append(all, change), append(counts, 1)
	}
	return all, counts
}

func packageTitle(pkg sourceview.PackageChange) string {
	return pkg.Directory + " (package " + cmp.Or(pkg.Name, "unknown") + ")"
}

// packageChanges writes the declarations of a package, or as many as fit. It
// returns "" if there is room for none.
func packageChanges(pkg sourceview.PackageChange, room int) (list string, complete bool) {
	end := ""
	if len(pkg.Rest) != 0 {
		end = "\timports, comments or moved declarations: " + someNames(pkg.Rest, true) + "\n"
	}
	if len(pkg.Broken) != 0 {
		end += "\tsyntax errors, so declarations can be missing: " + someNames(pkg.Broken, true) + "\n"
	}
	const noteAboutRest = 60 // bytes
	room -= len(end) + noteAboutRest
	var text strings.Builder
	text.WriteString(packageTitle(pkg) + "\n")
	changes, counts := joined(pkg.Changes)
	if len(changes) == 0 && text.Len() > room {
		return "", false
	}
	shown := 0 // of pkg.Changes
	for i, change := range changes {
		line := "\t" + changeWords[change.Kind] + " " + path.Base(change.File)
		if change.Kind != sourceview.Removed {
			line += ":" + lineRange(change)
		}
		line += " " + change.Head + "\n"
		if change.Before != "" {
			line += "\t\tbefore: " + change.Before + "\n"
		}
		if text.Len()+len(line) > room {
			if i == 0 {
				return "", false
			}
			fmt.Fprintf(&text, "\t... and %s\n", counted(pkg.Changes[shown:]))
			return text.String() + end, false
		}
		text.WriteString(line)
		shown += counts[i]
	}
	return text.String() + end, true
}

func lineRange(change sourceview.Change) string {
	if change.Last > change.First {
		return fmt.Sprintf("%d-%d", change.First, change.Last)
	}
	return strconv.Itoa(change.First)
}

// counted returns "3 new, 1 changed".
func counted(changes []sourceview.Change) string {
	count := make(map[sourceview.ChangeKind]int)
	for _, change := range changes {
		count[change.Kind]++
	}
	var parts []string
	for _, kind := range slices.Sorted(maps.Keys(count)) {
		parts = append(parts, fmt.Sprintf("%d %s", count[kind], changeWords[kind]))
	}
	return strings.Join(parts, ", ")
}

// someNames joins the names of files. Many files have only a number.
func someNames(files []string, short bool) string {
	size := 0
	for i, name := range files {
		if size += len(name) + 2; size > maxChangedNames && i > 0 {
			return strings.Join(baseNames(files[:i], short), ", ") + fmt.Sprintf(" and %d more", len(files)-i)
		}
	}
	return strings.Join(baseNames(files, short), ", ")
}

func baseNames(files []string, short bool) []string {
	if !short {
		return files
	}
	files = slices.Clone(files)
	for i, name := range files {
		files[i] = path.Base(name)
	}
	return files
}

// source writes the code of the new and the changed declarations, those of
// tests last.
func (s changedSet) source(room int) (string, bool) {
	var text strings.Builder
	left := 0
	for _, tests := range []bool{false, true} {
		for _, pkg := range s.packages {
			for _, change := range pkg.Changes {
				if change.Kind != sourceview.Added && change.Kind != sourceview.Changed || strings.HasSuffix(change.File, "_test.go") != tests {
					continue
				}
				block := fmt.Sprintf("\n%s:%s %s\n```go\n%s\n```\n", change.File, lineRange(change), changeWords[change.Kind], change.Source)
				if left != 0 || text.Len()+len(block)+len(changedSourceCut) > room {
					left++
					continue
				}
				text.WriteString(block)
			}
		}
	}
	if left != 0 {
		fmt.Fprintf(&text, "\n"+changedSourceCut, left)
	}
	return text.String(), left != 0
}

// queries returns the questions about the new and the changed declarations, and
// a note about those that one call cannot answer. With tests, calls in test
// files count, too.
func (s changedSet) queries(shows []string, tests bool) (all []queryQuestion, left string) {
	calls := 0
	var missing []string
	add := func(directory, symbol, file, show string) {
		question := queryQuestion{Symbol: symbol, File: filepath.Join(s.root, filepath.FromSlash(cmp.Or(file, directory))), Show: []string{show}}
		question.Tests = tests && aboutCalls(question.Show)
		last := len(all) - 1
		switch {
		case calls == maxChangedCalls || len(all) == maxChangedAsked:
			missing = append(missing, show+" of "+cmp.Or(symbol, file))
			return
		case last >= 0 && show != "references" && symbol != "" && all[last].File == question.File && all[last].Show[0] == show:
			all[last].Symbol += "|" + symbol // Each function has an answer anyway.
		default:
			all = append(all, question)
		}
		calls++
	}
	for _, pkg := range s.packages {
		symbols, functions, files := askable(pkg)
		for _, show := range shows {
			switch show {
			case "diagnostics":
				for _, file := range files {
					add(pkg.Directory, "", file, show)
				}
			case "references":
				for some := range slices.Chunk(symbols, maxChangedUses) {
					add(pkg.Directory, strings.Join(some, "|"), "", show)
				}
			default:
				for _, name := range functions {
					if name != "main" || pkg.Name != "main" || show == "callees" {
						add(pkg.Directory, name, "", show)
					}
				}
			}
		}
	}
	if len(missing) != 0 {
		left = "\nNot answered, because one command has a limit: " + someNames(missing, false) + ". Add a path to the command.\n"
	}
	return all, left
}

// askable returns what the other answers are about: the names of the new and the
// changed declarations, and all files on the disk that differ. Nothing uses a
// test, so names of test files are left out. The main function is only in the
// functions.
func askable(pkg sourceview.PackageChange) (symbols, functions, files []string) {
	files = slices.Concat(pkg.Rest, pkg.Broken)
	for _, change := range pkg.Changes {
		if change.Kind == sourceview.Removed {
			continue
		}
		files = append(files, change.File)
		if change.Kind == sourceview.Commented || strings.HasSuffix(change.File, "_test.go") {
			continue
		}
		for _, name := range change.Names {
			function := change.Token == token.FUNC
			if function && name == "init" || slices.Contains(symbols, name) || slices.Contains(functions, name) {
				continue
			}
			if function {
				functions = append(functions, name)
			}
			if !function || name != "main" || pkg.Name != "main" {
				symbols = append(symbols, name)
			}
		}
	}
	slices.Sort(files)
	return symbols, functions, slices.Compact(files)
}
