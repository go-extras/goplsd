package reminder

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// maxDiffPaths limits the paths in the suggested command. A diff of more files
// has them from a list that goplsd need not repeat.
const maxDiffPaths = 8

// otherDiff matches the options of git diff for another question than what has
// changed in the code, those for a part of the changes, and those for the index
// or for files outside Git.
var otherDiff = regexp.MustCompile(`^(--(\w*stat|name-|summary|check|quiet|cached|staged|no-index|no-patch|raw|submodule|word-diff|exit-code|output$|output=|relative=|diff-filter|find-object|skip-to|rotate-to|base$|ours$|theirs$)|-[sSGOR])`)

// withValue matches the options of git diff that take the next word as a value.
var withValue = regexp.MustCompile(`^(--(inter-hunk-context|(src|dst|line)-prefix|diff-algorithm|anchored|ws-error-highlight|ignore-matching-lines|output-indicator-\w+|color-moved-ws|max-depth)|-[Il])$`)

// changedQuery returns the shell line for the first git diff in a command, and
// its revision. An agent usually reads the changed functions as a whole after it.
func changedQuery(commands []command, dir string) (line, revision string) {
	for _, command := range commands {
		name, arguments := program(&command)
		for name == "git" && len(arguments) != 0 && (arguments[0].text == "--no-pager" || arguments[0].text == "-P") {
			arguments = arguments[1:]
		}
		if name != "git" || len(arguments) == 0 || arguments[0].text != "diff" || command.dir == "" {
			continue
		}
		revision, paths, ok := diffArguments(arguments[1:], command.dir)
		if !ok || !touchesGo(paths, command.dir) {
			continue
		}
		words := []string{"goplsd query"}
		if command.dir != dir {
			words = append(words, "-C", quote(filepath.ToSlash(command.dir)))
		}
		words = append(words, "--changed", quote(revision))
		for _, path := range paths {
			words = append(words, quote(path))
		}
		return strings.Join(words, " "), revision
	}
	return "", ""
}

// diffArguments returns the revision or the range, and the paths. Without a
// revision, git diff shows what is not staged.
func diffArguments(arguments []word, dir string) (revision string, paths []string, ok bool) {
	var revisions []string
	onlyPaths, value, relative := false, false, false
	for _, argument := range arguments {
		switch text := argument.text; {
		case argument.open:
			return "", nil, false
		case value:
			value = false
		case onlyPaths:
			paths = append(paths, text)
		case text == "--":
			onlyPaths = true
		case otherDiff.MatchString(text):
			return "", nil, false
		case text == "--relative" || text == "--no-relative":
			relative = text == "--relative"
		case strings.HasPrefix(text, "-"):
			value = withValue.MatchString(text)
		case len(paths) == 0 && !onDisk(resolve(dir, filepath.FromSlash(text))):
			revisions = append(revisions, text)
		default:
			paths = append(paths, text)
		}
	}
	if relative {
		if len(paths) != 0 {
			return "", nil, false // Both limit the diff.
		}
		paths = []string{"."}
	}
	switch {
	case len(paths) > maxDiffPaths || slices.ContainsFunc(paths, func(path string) bool { return strings.HasPrefix(path, "-") }):
		return "", nil, false
	case len(revisions) == 0:
		return "HEAD", paths, true
	case len(revisions) == 1:
		return revisions[0], paths, true
	case len(revisions) == 2 && !strings.Contains(revisions[0]+revisions[1], ".."):
		if revisions[1] == "HEAD" {
			return revisions[0], paths, true
		}
		return revisions[0] + ".." + revisions[1], paths, true
	}
	return "", nil, false
}

// changedSince says what the command compares. This can be more than the diff,
// which starts at the revision itself and can be about the index.
func changedSince(revision string) string {
	from, end, _ := strings.Cut(revision, "..")
	if from == "" {
		from = "HEAD"
	}
	since := "since the last commit in common with " + from
	if from == "HEAD" {
		since = "since HEAD"
	}
	if end = strings.TrimPrefix(end, "."); end != "" && end != "HEAD" {
		return "up to " + end + " " + since
	}
	return since + ", with all that is not committed"
}

func onDisk(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// touchesGo reports whether a diff can have Go files of a module.
func touchesGo(paths []string, dir string) bool {
	if len(paths) == 0 {
		return moduleOf(dir) != ""
	}
	return slices.ContainsFunc(paths, func(path string) bool {
		if strings.HasPrefix(path, ":") {
			return moduleOf(dir) != "" // a pattern of Git
		}
		extension := filepath.Ext(path)
		path = resolve(dir, filepath.FromSlash(path))
		if info, err := os.Stat(path); err != nil || !info.IsDir() {
			return extension == ".go" && moduleOf(path) != ""
		}
		return moduleOf(path) != ""
	})
}
