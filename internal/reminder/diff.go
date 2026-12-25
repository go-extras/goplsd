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
// changed in the code, and those for the index or for files outside Git.
var otherDiff = regexp.MustCompile(`^(--(\w*stat|name-|summary|check|quiet|cached|staged|no-index|no-patch|raw|submodule|word-diff|exit-code|output)|-[sSGO])`)

// changedQuery returns the shell line for the first git diff in a command. An
// agent usually reads the changed functions as a whole after it.
func changedQuery(commands []command, dir string) string {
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
		return strings.Join(words, " ")
	}
	return ""
}

// diffArguments returns the revision or the range, and the paths. Without a
// revision, git diff shows what is not staged.
func diffArguments(arguments []word, dir string) (revision string, paths []string, ok bool) {
	var revisions []string
	onlyPaths := false
	for _, argument := range arguments {
		switch text := argument.text; {
		case argument.open:
			return "", nil, false
		case onlyPaths:
			paths = append(paths, text)
		case text == "--":
			onlyPaths = true
		case otherDiff.MatchString(text):
			return "", nil, false
		case strings.HasPrefix(text, "-"):
		case len(paths) == 0 && !onDisk(resolve(dir, filepath.FromSlash(text))):
			revisions = append(revisions, text)
		default:
			paths = append(paths, text)
		}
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
