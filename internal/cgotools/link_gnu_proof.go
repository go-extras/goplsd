package cgotools

import (
	"bytes"
	"errors"
	"unicode/utf8"
)

func parseGNULinkInfo(dir, workDir, output string, data []byte) (map[string]bool, error) {
	// GNU ld writes one unescaped input per continuation line and then
	// adds empty rules for those inputs. Splitting on whitespace would
	// corrupt paths containing spaces, and treating the empty rules as
	// additional inputs would accidentally include their colons.
	body, ok := bytes.CutPrefix(data, []byte(output+": \\\n"))
	if !ok {
		return nil, errors.New("invalid GNU linker dependency target")
	}
	files := make(map[string]bool)
	for line := range bytes.Lines(body) {
		value, ok := bytes.CutPrefix(line, []byte("  "))
		if !ok {
			return nil, errors.New("invalid GNU linker dependency line")
		}
		value, ok = bytes.CutSuffix(value, []byte{'\n'})
		if !ok {
			return nil, errors.New("unterminated GNU linker dependency line")
		}
		value, continued := bytes.CutSuffix(value, []byte(" \\"))
		if !validLinkPath(value) {
			return nil, errors.New("invalid GNU linker dependency path")
		}
		path := linkPath(dir, string(value))
		if !privateLinkInput(workDir, path) {
			files[path] = true
		}
		if !continued {
			return files, nil
		}
	}
	return nil, errors.New("incomplete GNU linker dependencies")
}

// GNU ld's C-locale verbose trace reports attempted opens, including those
// in its implicit search directories and those made by an unsuccessful link.
func gnuSearchPaths(dir, workDir string, data []byte, includeOpened bool) ([]string, bool, error) {
	var paths []string
	var isGNU bool
	for line := range bytes.Lines(data) {
		line = bytes.TrimSuffix(line, []byte{'\n'})
		if bytes.HasPrefix(line, []byte("GNU ld ")) {
			isGNU = true
			continue
		}
		if !isGNU {
			continue
		}
		value, ok := bytes.CutPrefix(line, []byte("attempt to open "))
		if !ok {
			continue
		}
		value, failed := bytes.CutSuffix(value, []byte(" failed"))
		if !failed {
			value, ok = bytes.CutSuffix(value, []byte(" succeeded"))
			if !ok {
				return nil, true, errors.New("invalid GNU linker search record")
			}
			if !includeOpened {
				continue
			}
		}
		if !validLinkPath(value) {
			return nil, true, errors.New("invalid GNU linker search path")
		}
		path := linkPath(dir, string(value))
		if !privateLinkInput(workDir, path) {
			paths = append(paths, path)
		}
	}
	return paths, isGNU, nil
}

func validLinkPath(value []byte) bool {
	return len(value) != 0 && utf8.Valid(value) && bytes.IndexByte(value, 0) < 0
}
