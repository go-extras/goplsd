// Package safefs provides bounded, descriptor-relative reads of regular files.
// Callers own the directory authority and retain its handle for the operation.
package safefs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
)

var (
	ErrNotRegular = errors.New("selected entry is not a regular file")
	ErrChanged    = errors.New("selected entry changed during the read")
	ErrTooLarge   = errors.New("selected entry exceeds its byte budget")
)

// OpenRoot anchors subsequent operations to a directory descriptor. The final
// dot is deliberate: it requires directory traversal before the final open, so
// replacing the requested directory with a FIFO cannot block OpenRoot on Unix.
func OpenRoot(path string) (*os.Root, error) {
	if !filepath.IsAbs(path) {
		return nil, fs.ErrInvalid
	}
	root, err := os.OpenRoot(path + string(os.PathSeparator) + ".")
	if err != nil {
		return nil, err
	}
	return retainRoot(root)
}

// OpenDirectory opens a child directory within the supplied authority. Its
// descriptor remains attached to the checked directory across path renames.
func OpenDirectory(root *os.Root, name string) (*os.Root, fs.FileInfo, error) {
	directory, err := root.OpenRoot(name + string(os.PathSeparator) + ".")
	if err != nil {
		return nil, nil, err
	}
	info, err := directory.Stat(".")
	if err != nil || !info.IsDir() {
		return nil, nil, errors.Join(err, ErrNotRegular, directory.Close())
	}
	return directory, info, nil
}

// OpenRegular rejects final symlinks and special files. Root.OpenFile enforces
// containment even if an intermediate component changes after Lstat. Unix uses
// O_NONBLOCK so a last-component replacement by a FIFO cannot stall the open.
// Both pathname observations and descriptor identity must agree before reading.
func OpenRegular(root *os.Root, name string) (*os.File, fs.FileInfo, error) {
	return openRegular(root, name, nil)
}

func openRegular(root *os.Root, name string, before fs.FileInfo) (*os.File, fs.FileInfo, error) {
	verifyNameBeforeRead := before == nil
	if verifyNameBeforeRead {
		var err error
		before, err = root.Lstat(name)
		if err != nil {
			return nil, nil, err
		}
	}
	if !before.Mode().IsRegular() {
		return nil, nil, ErrNotRegular
	}
	file, err := root.OpenFile(name, os.O_RDONLY|nonblockingReadFlag, 0)
	if err != nil {
		return nil, nil, err
	}
	opened, err := file.Stat()
	if err != nil {
		return nil, nil, errors.Join(err, file.Close())
	}
	if !opened.Mode().IsRegular() {
		return nil, nil, errors.Join(ErrNotRegular, file.Close())
	}
	if !os.SameFile(before, opened) {
		return nil, nil, errors.Join(ErrChanged, file.Close())
	}
	if verifyNameBeforeRead {
		after, err := root.Lstat(name)
		if err != nil {
			return nil, nil, errors.Join(err, file.Close())
		}
		if !after.Mode().IsRegular() {
			return nil, nil, errors.Join(ErrNotRegular, file.Close())
		}
		if !os.SameFile(opened, after) {
			return nil, nil, errors.Join(ErrChanged, file.Close())
		}
	}
	return file, opened, nil
}

// ReadFile returns at most maxBytes from a checked regular file. Missing paths
// retain os.ErrNotExist so callers can distinguish an allowed absent endpoint.
func ReadFile(ctx context.Context, root *os.Root, name string, maxBytes int64) ([]byte, fs.FileInfo, error) {
	var content bytes.Buffer
	info, err := copyFile(ctx, root, name, nil, maxBytes, &content, nil)
	if err != nil {
		return nil, nil, err
	}
	return content.Bytes(), info, nil
}

// HashFile streams file contents instead of allocating a file-sized buffer.
func HashFile(ctx context.Context, root *os.Root, name string, maxBytes int64) ([sha256.Size]byte, fs.FileInfo, error) {
	return hashFile(ctx, root, name, nil, maxBytes, nil)
}

// HashObservedFile compares the opened object's identity to the caller's
// preceding root.Lstat(name) before reading. It checks the name and metadata
// against the still-open descriptor after hashing. The caller owns the buffer.
func HashObservedFile(ctx context.Context, root *os.Root, name string, before fs.FileInfo, maxBytes int64, buffer []byte) ([sha256.Size]byte, fs.FileInfo, error) {
	if before == nil {
		return [sha256.Size]byte{}, nil, fs.ErrInvalid
	}
	return hashFile(ctx, root, name, before, maxBytes, buffer)
}

// HashObservedPrefix reads a bounded probe through the same checked file
// descriptor as HashObservedFile. Select returns the prefix length to hash,
// or zero to hash the complete file. A nil selector uses the probe length
// only when the file has bytes left after it. The complete size remains
// subject to the byte budget even when only a prefix is hashed.
func HashObservedPrefix(ctx context.Context, root *os.Root, name string, observed fs.FileInfo, maxBytes int64, probe, buffer []byte, selectPrefix func([]byte) int) (_ [sha256.Size]byte, _ fs.FileInfo, _ int, err error) {
	if observed == nil || maxBytes < 0 || maxBytes == math.MaxInt64 || len(probe) == 0 {
		return [sha256.Size]byte{}, nil, 0, fs.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return [sha256.Size]byte{}, nil, 0, err
	}
	file, before, err := openRegular(root, name, observed)
	if err != nil {
		return [sha256.Size]byte{}, nil, 0, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	if before.Size() < 0 || before.Size() > maxBytes {
		return [sha256.Size]byte{}, nil, 0, ErrTooLarge
	}
	reader := contextReader{ctx, file}
	probe = probe[:min(int64(len(probe)), before.Size())]
	n, err := io.ReadFull(reader, probe)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return [sha256.Size]byte{}, nil, 0, ErrChanged
	}
	if err != nil {
		return [sha256.Size]byte{}, nil, 0, err
	}
	prefix := n
	if selectPrefix != nil {
		prefix = selectPrefix(probe)
	}
	if prefix > 0 && prefix <= n && int64(prefix) < before.Size() {
		after, err := verifyObservedRead(ctx, root, name, before)
		if err != nil {
			return [sha256.Size]byte{}, nil, 0, err
		}
		return sha256.Sum256(probe[:prefix]), after, prefix, nil
	}
	hash := sha256.New()
	_, _ = hash.Write(probe)
	remaining, err := io.CopyBuffer(hash, io.LimitReader(reader, maxBytes-int64(n)+1), buffer)
	if err != nil {
		return [sha256.Size]byte{}, nil, 0, err
	}
	if int64(n)+remaining > maxBytes {
		return [sha256.Size]byte{}, nil, 0, ErrTooLarge
	}
	if int64(n)+remaining != before.Size() {
		return [sha256.Size]byte{}, nil, 0, ErrChanged
	}
	after, err := verifyObservedRead(ctx, root, name, before)
	if err != nil {
		return [sha256.Size]byte{}, nil, 0, err
	}
	return [sha256.Size]byte(hash.Sum(nil)), after, 0, nil
}

func hashFile(ctx context.Context, root *os.Root, name string, before fs.FileInfo, maxBytes int64, buffer []byte) ([sha256.Size]byte, fs.FileInfo, error) {
	if len(buffer) == 0 {
		buffer = nil
	}
	hash := sha256.New()
	info, err := copyFile(ctx, root, name, before, maxBytes, hash, buffer)
	if err != nil {
		return [sha256.Size]byte{}, nil, err
	}
	var digest [sha256.Size]byte
	_ = hash.Sum(digest[:0])
	return digest, info, nil
}

func copyFile(ctx context.Context, root *os.Root, name string, observed fs.FileInfo, maxBytes int64, destination io.Writer, buffer []byte) (_ fs.FileInfo, err error) {
	if maxBytes < 0 || maxBytes == math.MaxInt64 {
		return nil, fs.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	file, before, err := openRegular(root, name, observed)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	if before.Size() < 0 || before.Size() > maxBytes {
		return nil, ErrTooLarge
	}
	n, err := io.CopyBuffer(destination, contextReader{ctx, io.LimitReader(file, maxBytes+1)}, buffer)
	if err != nil {
		return nil, err
	}
	if n > maxBytes {
		return nil, ErrTooLarge
	}
	if n != before.Size() {
		return nil, ErrChanged
	}
	if observed != nil {
		return verifyObservedRead(ctx, root, name, before)
	}
	return verifyRead(ctx, file, before)
}

// The opened descriptor remains live while this checks the pathname. Matching
// identity makes the pathname's metadata another observation of that object.
func verifyObservedRead(ctx context.Context, root *os.Root, name string, before fs.FileInfo) (fs.FileInfo, error) {
	after, err := root.Lstat(name)
	if err != nil {
		return nil, errors.Join(ErrChanged, err)
	}
	return verifiedMetadata(ctx, before, after)
}

func verifyRead(ctx context.Context, file *os.File, before fs.FileInfo) (fs.FileInfo, error) {
	after, err := file.Stat()
	if err != nil {
		return nil, err
	}
	return verifiedMetadata(ctx, before, after)
}

func verifiedMetadata(ctx context.Context, before, after fs.FileInfo) (fs.FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !after.Mode().IsRegular() || !os.SameFile(before, after) || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) || after.Mode() != before.Mode() {
		return nil, ErrChanged
	}
	return after, nil
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(buffer []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(buffer)
}
