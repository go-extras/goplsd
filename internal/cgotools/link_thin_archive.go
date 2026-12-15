package cgotools

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/go-extras/goplsd/internal/safefs"
)

const (
	thinArchiveMagic = "!<thin>\n"
	arHeaderBytes    = 60
	maxThinMembers   = 1024
)

// GNU ld lists a thin archive in its dependency file, but omits objects
// referenced by that archive. Observe the external members too, including
// missing members when Go prepares an external-linking fallback.
func observeThinArchives(ctx context.Context, files []compilerFile) ([]compilerFile, error) {
	seen := make(map[string]bool, len(files))
	for _, file := range files {
		seen[file.Path] = true
	}
	base := len(files)
	for i := 0; i < len(files); i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		archive := files[i]
		if archive.Physical == "" {
			continue
		}
		members, err := thinArchiveMembers(archive.Physical)
		if err != nil {
			return nil, err
		}
		// Use the archive's lookup spelling. Cleaning a parent component
		// can change the member's location if a search root is a symlink.
		parent := archive.Path[:strings.LastIndexByte(archive.Path, filepath.Separator)]
		for _, member := range members {
			path := linkPath(parent, member)
			if seen[path] {
				continue
			}
			if len(files)-base >= maxThinMembers {
				return nil, errors.New("too many thin archive dependencies")
			}
			file, err := observeCompilerFile(ctx, path)
			if err != nil {
				return nil, err
			}
			seen[path] = true
			files = append(files, file)
		}
	}
	return files, nil
}

func thinArchiveMembers(path string) (_ []string, resultErr error) {
	root, err := safefs.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	file, info, err := safefs.OpenRegular(root, filepath.Base(path))
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	var magic [len(thinArchiveMagic)]byte
	if _, err := file.ReadAt(magic[:], 0); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		return nil, err
	}
	if string(magic[:]) != thinArchiveMagic {
		return nil, nil
	}
	return readThinArchiveMembers(file, info.Size())
}

func readThinArchiveMembers(file io.ReaderAt, size int64) ([]string, error) {
	var names []byte
	var members []string
	var header [arHeaderBytes]byte
	for offset := int64(len(thinArchiveMagic)); offset < size; {
		if _, err := file.ReadAt(header[:], offset); err != nil {
			return nil, err
		}
		offset += arHeaderBytes
		if string(header[58:]) != "`\n" {
			return nil, errors.New("invalid thin archive member header")
		}
		name := strings.TrimSpace(string(header[:16]))
		switch name {
		case "/", "/SYM64/", "//":
			// Symbol and name tables are stored inside the archive. The
			// object sizes in ordinary member headers are external.
			length, err := strconv.ParseInt(strings.TrimSpace(string(header[48:58])), 10, 64)
			if err != nil || length < 0 || length+length%2 > size-offset {
				return nil, errors.New("invalid thin archive table size")
			}
			if name == "//" {
				if length > maxCompilerRecord {
					return nil, errors.New("thin archive name table exceeds its limit")
				}
				names = make([]byte, int(length))
				if _, err := file.ReadAt(names, offset); err != nil {
					return nil, err
				}
			}
			offset += length + length%2
		default:
			path, err := thinMemberName(name, names)
			if err != nil {
				return nil, err
			}
			if len(members) >= maxThinMembers {
				return nil, errors.New("too many thin archive members")
			}
			members = append(members, path)
		}
	}
	return members, nil
}

func thinMemberName(name string, names []byte) (string, error) {
	if reference, ok := strings.CutPrefix(name, "/"); ok {
		// A nested member can specify an offset within another archive.
		// The external dependency is that entire archive.
		index, _, _ := strings.Cut(reference, ":")
		offset, err := strconv.ParseUint(index, 10, 32)
		if err != nil || offset >= uint64(len(names)) {
			return "", errors.New("invalid thin archive name offset")
		}
		value, _, ok := bytes.Cut(names[offset:], []byte("/\n"))
		if !ok || !validLinkPath(value) {
			return "", errors.New("invalid thin archive member name")
		}
		return string(value), nil
	}
	name = strings.TrimSuffix(name, "/")
	if !validLinkPath([]byte(name)) {
		return "", errors.New("invalid thin archive member name")
	}
	return name, nil
}
