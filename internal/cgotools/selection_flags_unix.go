//go:build darwin || linux

package cgotools

import (
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/sys/unix"
)

var simpleDefine = regexp.MustCompile("^-D[A-Za-z_][A-Za-z0-9_]*(=[A-Za-z0-9_]*)?$")

func (s *compilerSelection) retired(name string) bool {
	if filepath.Clean(name) != name {
		return false
	}
	relative, err := filepath.Rel(s.work, name)
	if err != nil {
		return false
	}
	base, ok := goWorkPath(relative)
	return ok && (s.recording || s.missingPath(filepath.Join(s.work, base)))
}

func (s *compilerSelection) includeRoots(c compilerCall, flags []string) ([]string, bool) {
	var dirs []string
	for i := 0; i < len(flags); i++ {
		arg := flags[i]
		if safeCFlag(arg) || simpleDefine.MatchString(arg) && !strings.Contains(arg, "__has_include") {
			continue
		}
		dir, ok := strings.CutPrefix(arg, "-I")
		if !ok {
			return nil, false
		}
		if dir == "" {
			i++
			if i == len(flags) {
				return nil, false
			}
			dir = flags[i]
		}
		if dir == "" || dir == "-" || strings.HasPrefix(dir, "=") || strings.HasPrefix(dir, "$") {
			return nil, false
		}
		if !filepath.IsAbs(dir) {
			dir = c.Dir + "/" + dir
		}
		dir = strings.TrimRight(dir, "/")
		if strings.HasPrefix(dir, s.work+"/go-build") {
			if !s.retired(dir) {
				return nil, false
			}
			dirs = append(dirs, dir)
			continue
		}
		st, ok := s.lookup(dir)
		if !ok || st.inode != 0 && st.mode&unix.S_IFMT != unix.S_IFDIR {
			return nil, false
		}
		if st.inode != 0 {
			dirs = append(dirs, dir)
		}
	}
	return dirs, true
}
