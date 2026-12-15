package engine

import (
	"context"
	"crypto/sha256"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/safefs"
	"github.com/go-extras/goplsd/internal/watch"
)

const maxCgoFileBytes = 256 << 20

// cgoFile binds a selected pathname to the physical file and bytes observed
// before the session's build. A named input may also be absent.
type cgoFile struct {
	path, physical string
	limit          int64
	info           fs.FileInfo
	digest         [sha256.Size]byte
	proof          watch.FileDigestProof
}

func captureCgoFile(ctx context.Context, path string, info fs.FileInfo, limit int64) (cgoFile, error) {
	physical, err := filepath.EvalSymlinks(path)
	if err != nil {
		return cgoFile{}, err
	}
	digest, proof, err := watch.ProveFileDigest(ctx, physical, limit)
	if err != nil {
		return cgoFile{}, err
	}
	file := cgoFile{path: path, physical: physical, limit: limit, info: info, digest: digest, proof: proof}
	if !file.stillBound() {
		return cgoFile{}, safefs.ErrChanged
	}
	return file, nil
}

func (c cgoFile) stillBound() bool {
	resolved, err := filepath.EvalSymlinks(c.path)
	if err != nil || resolved != c.physical {
		return false
	}
	info, err := os.Stat(resolved)
	return err == nil && c.matchesInfo(info)
}

func (c cgoFile) matchesInfo(info fs.FileInfo) bool {
	return info != nil && os.SameFile(c.info, info) && c.info.Mode() == info.Mode() &&
		c.info.Size() == info.Size() && c.info.ModTime().Equal(info.ModTime())
}

func (c cgoFile) matchesBytes(ctx context.Context) bool {
	if c.proof != (watch.FileDigestProof{}) {
		return c.proof.Matches(ctx, c.physical, c.limit) && c.stillBound()
	}
	digest, _, err := watch.ProveFileDigest(ctx, c.physical, c.limit)
	return err == nil && digest == c.digest && c.stillBound()
}

func (c cgoFile) current(ctx context.Context) bool {
	info, err := os.Stat(c.path)
	if c.info == nil {
		return errors.Is(err, os.ErrNotExist)
	}
	return err == nil && c.matchesInfo(info) && c.matchesBytes(ctx)
}

func observeNamedCgoFiles(ctx context.Context, names []string) ([]cgoFile, error) {
	inputs := make([]cgoFile, 0, len(names))
	for _, path := range names {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			inputs = append(inputs, cgoFile{path: path})
			continue
		}
		if err != nil {
			return nil, err
		}
		input, err := captureCgoFile(ctx, path, info, maxCgoFileBytes)
		if err != nil {
			return nil, err
		}
		inputs = append(inputs, input)
	}
	return inputs, nil
}

// cgoFlagFiles collects inputs named directly by absolute path in the
// effective profile flags. Include or library search roots grant no new
// observation scope. Resolved inputs found by searching need another proof.
func cgoFlagFiles(linkerFlags string, compilerFlags ...string) ([]string, error) {
	var names []string
	for _, value := range compilerFlags {
		flags, err := project.SplitGoFlags(value)
		if err != nil {
			return nil, err
		}
		for i := 0; i+1 < len(flags); i++ {
			switch flags[i] {
			case "-include", "-imacros", "-include-pch":
				i++
				if filepath.IsAbs(flags[i]) {
					names = append(names, flags[i])
				}
			}
		}
	}
	flags, err := project.SplitGoFlags(linkerFlags)
	if err != nil {
		return nil, err
	}
	for i := 0; i < len(flags); i++ {
		flag := flags[i]
		switch flag {
		case "-L", "-l", "-F", "-framework", "-Xlinker", "-rpath", "-isysroot", "--sysroot", "-arch", "-target", "-z", "-u":
			i++ // option operand, not a positional linker input
		default:
			if filepath.IsAbs(flag) && cgoLinkInput(filepath.Base(flag)) {
				names = append(names, flag)
			}
		}
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

func cgoLinkInput(name string) bool {
	name = strings.ToLower(name)
	switch filepath.Ext(name) {
	case ".a", ".o", ".so", ".dylib", ".tbd", ".lib", ".dll":
		return true
	default:
		return strings.Contains(name, ".so.")
	}
}
