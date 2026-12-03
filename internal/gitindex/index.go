// Package gitindex reads the narrow, ordinary Git index layout used to prove
// content equivalence between already qualified linked worktrees. It is not a
// general Git implementation: unsupported repository features fail closed.
package gitindex

import (
	"bytes"
	"crypto/sha1" // #nosec G505 -- SHA-1 is required to verify ordinary Git index files, not for security decisions.
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	maximumIndexBytes   = 64 << 20
	maximumIndexEntries = 1_000_000
	sha1Bytes           = sha1.Size
	entryFixedBytes     = 40 + sha1Bytes + 2
)

var ErrUnsupported = errors.New("unsupported Git index")

type Entry struct {
	Path     string
	Modified time.Time
	Size     int64
	Mode     uint32
}

type Index struct {
	Entries []Entry
	Content [sha256.Size]byte
	proof   fileProof
}

type fileProof struct {
	path     string
	identity fs.FileInfo
	modified time.Time
	size     int64
}

func ReadSHA1(path string) (_ Index, resultErr error) {
	file, err := os.Open(path) // #nosec G304 -- the caller supplies an owner-qualified Git administration path.
	if err != nil {
		return Index{}, err
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	info, err := file.Stat()
	if err != nil || info.Size() < 12+sha1Bytes || info.Size() > maximumIndexBytes {
		return Index{}, errors.Join(ErrUnsupported, err)
	}
	data := make([]byte, info.Size())
	if _, err := file.ReadAt(data, 0); err != nil {
		return Index{}, err
	}
	if after, err := file.Stat(); err != nil || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		return Index{}, errors.Join(ErrUnsupported, err)
	}
	contentEnd := len(data) - sha1Bytes
	checksum := sha1.Sum(data[:contentEnd]) // #nosec G401 -- verifies Git's specified SHA-1 checksum only.
	if !bytes.Equal(checksum[:], data[contentEnd:]) {
		return Index{}, fmt.Errorf("%w: checksum", ErrUnsupported)
	}
	if string(data[:4]) != "DIRC" {
		return Index{}, fmt.Errorf("%w: signature", ErrUnsupported)
	}
	version, count := binary.BigEndian.Uint32(data[4:8]), binary.BigEndian.Uint32(data[8:12])
	if version != 2 || count > maximumIndexEntries {
		return Index{}, fmt.Errorf("%w: version %d or entry count", ErrUnsupported, version)
	}
	entries := make([]Entry, 0, count)
	digest := sha256.New()
	offset := 12
	var previous string
	for range count {
		start := offset
		if contentEnd-offset < entryFixedBytes {
			return Index{}, fmt.Errorf("%w: truncated entry", ErrUnsupported)
		}
		mtimeSeconds := binary.BigEndian.Uint32(data[offset+8 : offset+12])
		mtimeNanos := binary.BigEndian.Uint32(data[offset+12 : offset+16])
		mode := binary.BigEndian.Uint32(data[offset+24 : offset+28])
		size := binary.BigEndian.Uint32(data[offset+36 : offset+40])
		oid := data[offset+40 : offset+40+sha1Bytes]
		flags := binary.BigEndian.Uint16(data[offset+40+sha1Bytes : offset+entryFixedBytes])
		permissions := mode & 0x01ff
		if flags&0xf000 != 0 || mode&0xffff0000 != 0 || mode&0xf000 != 0x8000 || mode&0x0e00 != 0 ||
			(permissions != 0o644 && permissions != 0o755) {
			return Index{}, fmt.Errorf("%w: flags or mode", ErrUnsupported)
		}
		offset += entryFixedBytes
		end := bytes.IndexByte(data[offset:contentEnd], 0)
		if end < 0 {
			return Index{}, fmt.Errorf("%w: unterminated path", ErrUnsupported)
		}
		pathBytes := data[offset : offset+end]
		path := string(pathBytes)
		if path == "" || path <= previous || !validPath(path) {
			return Index{}, fmt.Errorf("%w: invalid path", ErrUnsupported)
		}
		if encoded := int(flags & 0x0fff); encoded != 0x0fff && encoded != len(pathBytes) {
			return Index{}, fmt.Errorf("%w: path length", ErrUnsupported)
		}
		previous = path
		entries = append(entries, Entry{Path: path, Modified: time.Unix(int64(mtimeSeconds), int64(mtimeNanos)), Size: int64(size), Mode: mode})
		var length [4]byte
		binary.BigEndian.PutUint32(length[:], uint32(len(pathBytes))) // #nosec G115 -- index paths are bounded by the index file.
		_, _ = digest.Write(length[:])
		_, _ = digest.Write(pathBytes)
		_, _ = digest.Write(data[start+24 : start+28])
		_, _ = digest.Write(oid)
		offset += end + 1
		padded := start + ((offset - start + 7) &^ 7)
		if padded > contentEnd || !allZero(data[offset:padded]) {
			return Index{}, fmt.Errorf("%w: entry padding", ErrUnsupported)
		}
		offset = padded
	}
	for offset < contentEnd {
		if contentEnd-offset < 8 {
			return Index{}, fmt.Errorf("%w: truncated extension", ErrUnsupported)
		}
		signature := data[offset : offset+4]
		size := int(binary.BigEndian.Uint32(data[offset+4 : offset+8]))
		offset += 8
		if size < 0 || size > contentEnd-offset {
			return Index{}, fmt.Errorf("%w: extension size", ErrUnsupported)
		}
		if signature[0] < 'A' || signature[0] > 'Z' {
			return Index{}, fmt.Errorf("%w: required extension %q", ErrUnsupported, signature)
		}
		offset += size
	}
	return Index{Entries: entries, Content: [sha256.Size]byte(digest.Sum(nil)),
		proof: fileProof{path: path, identity: info, modified: info.ModTime(), size: info.Size()}}, nil
}

func (i Index) Current() bool {
	info, err := os.Stat(i.proof.path)
	return err == nil && i.proof.identity != nil && os.SameFile(i.proof.identity, info) &&
		info.Size() == i.proof.size && info.ModTime().Equal(i.proof.modified)
}

func (i Index) Find(path string) (Entry, bool) {
	position, found := slices.BinarySearchFunc(i.Entries, path, func(entry Entry, target string) int {
		return strings.Compare(entry.Path, target)
	})
	if !found {
		return Entry{}, false
	}
	return i.Entries[position], true
}

func (e Entry) Matches(size int64, mode fs.FileMode, modified time.Time) bool {
	if e.Size != size || !e.Modified.Equal(modified) || !mode.IsRegular() {
		return false
	}
	executable := mode.Perm()&0o111 != 0
	return executable == (e.Mode&0o111 != 0)
}

func validPath(path string) bool {
	local := filepath.FromSlash(path)
	if !filepath.IsLocal(local) || filepath.ToSlash(local) != path {
		return false
	}
	for component := range strings.SplitSeq(path, "/") {
		if component == "" || component == "." || component == ".." || component == ".git" {
			return false
		}
	}
	return true
}

func allZero(data []byte) bool {
	for _, value := range data {
		if value != 0 {
			return false
		}
	}
	return true
}
