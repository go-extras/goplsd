package semanticindex

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"slices"
	"time"

	"github.com/go-extras/goplsd/internal/watch"
)

const (
	maxRetainedExternalInputs   = 4 << 20
	maxRetainedExternalDecoded  = 64 << 20
	maxRetainedExternalPath     = 1 << 20
	maxRetainedExternalIdentity = 1 << 10
)

func retainExternalInputs(inputs watch.Snapshot) ([]byte, error) {
	output := limitedOutput{max: maxRetainedExternalInputs}
	compressed, err := gzip.NewWriterLevel(&output, gzip.BestSpeed)
	if err != nil {
		return nil, err
	}
	write := func(data []byte) error {
		_, err := compressed.Write(data)
		return err
	}
	var number [binary.MaxVarintLen64]byte
	writeUvarint := func(value uint64) error {
		return write(number[:binary.PutUvarint(number[:], value)])
	}
	writeVarint := func(value int64) error {
		return write(number[:binary.PutVarint(number[:], value)])
	}
	paths := slices.Sorted(maps.Keys(inputs.Entries))
	if err := writeUvarint(uint64(len(paths))); err != nil {
		return nil, errors.Join(err, compressed.Close())
	}
	var decodedBytes int64
	for _, path := range paths {
		entry := inputs.Entries[path]
		decodedBytes += int64(len(path) + len(entry.Digest) + len(entry.ReuseIdentity) + len(entry.DirectoryIdentity) + 6*binary.MaxVarintLen64)
		if len(path) > maxRetainedExternalPath || len(entry.DirectoryIdentity) > maxRetainedExternalIdentity || decodedBytes > maxRetainedExternalDecoded || entry.Size < 0 || entry.HeaderBytes < 0 {
			return nil, errors.Join(ErrInputBudget, compressed.Close())
		}
		if err := writeUvarint(uint64(len(path))); err != nil {
			return nil, errors.Join(err, compressed.Close())
		}
		for _, part := range [][]byte{[]byte(path), entry.Digest[:], entry.ReuseIdentity[:]} {
			if err := write(part); err != nil {
				return nil, errors.Join(err, compressed.Close())
			}
		}
		if err := writeUvarint(uint64(len(entry.DirectoryIdentity))); err != nil {
			return nil, errors.Join(err, compressed.Close())
		}
		if err := write([]byte(entry.DirectoryIdentity)); err != nil {
			return nil, errors.Join(err, compressed.Close())
		}
		if err := writeVarint(entry.Size); err != nil {
			return nil, errors.Join(err, compressed.Close())
		}
		if err := writeUvarint(uint64(entry.Mode)); err != nil {
			return nil, errors.Join(err, compressed.Close())
		}
		if err := writeVarint(entry.Modified.Unix()); err != nil {
			return nil, errors.Join(err, compressed.Close())
		}
		if err := writeVarint(int64(entry.Modified.Nanosecond())); err != nil {
			return nil, errors.Join(err, compressed.Close())
		}
		if err := writeVarint(int64(entry.HeaderBytes)); err != nil {
			return nil, errors.Join(err, compressed.Close())
		}
	}
	if err := compressed.Close(); err != nil {
		return nil, err
	}
	return slices.Clone(output.buffer.Bytes()), nil
}

func restoreExternalInputs(data []byte, witness *externalWitness) (watch.Snapshot, error) {
	if witness == nil || witness.maxFiles <= 0 || witness.inputFiles < 0 {
		return watch.Snapshot{}, ErrInputsChanged
	}
	compressed, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return watch.Snapshot{}, err
	}
	limited := &io.LimitedReader{R: compressed, N: maxRetainedExternalDecoded + 1}
	reader := bufio.NewReader(limited)
	count, err := binary.ReadUvarint(reader)
	if err != nil {
		return watch.Snapshot{}, errors.Join(err, compressed.Close(), ErrInputsChanged)
	}
	if count > uint64(witness.maxFiles) {
		return watch.Snapshot{}, errors.Join(compressed.Close(), ErrInputBudget)
	}
	if count != uint64(witness.inputFiles) {
		return watch.Snapshot{}, errors.Join(fmt.Errorf("retained input count %d does not match %d", count, witness.inputFiles),
			compressed.Close(), ErrInputsChanged)
	}
	// #nosec G115 -- count exactly equals the non-negative int field inputFiles above.
	entries := make(map[string]watch.Fingerprint, int(count))
	for range count {
		length, err := binary.ReadUvarint(reader)
		if err != nil || length > maxRetainedExternalPath {
			return watch.Snapshot{}, errors.Join(err, compressed.Close(), ErrInputBudget)
		}
		path := make([]byte, int(length))
		var entry watch.Fingerprint
		if _, err := io.ReadFull(reader, path); err != nil {
			return watch.Snapshot{}, errors.Join(err, compressed.Close())
		}
		if _, err := io.ReadFull(reader, entry.Digest[:]); err != nil {
			return watch.Snapshot{}, errors.Join(err, compressed.Close())
		}
		if _, err := io.ReadFull(reader, entry.ReuseIdentity[:]); err != nil {
			return watch.Snapshot{}, errors.Join(err, compressed.Close())
		}
		identityLength, err := binary.ReadUvarint(reader)
		if err != nil || identityLength > maxRetainedExternalIdentity {
			return watch.Snapshot{}, errors.Join(err, compressed.Close(), ErrInputBudget)
		}
		identity := make([]byte, int(identityLength))
		if _, err := io.ReadFull(reader, identity); err != nil {
			return watch.Snapshot{}, errors.Join(err, compressed.Close())
		}
		entry.DirectoryIdentity = string(identity)
		entry.Size, err = binary.ReadVarint(reader)
		if err != nil || entry.Size < 0 {
			return watch.Snapshot{}, errors.Join(err, compressed.Close(),
				fmt.Errorf("invalid retained input size %d: %w", entry.Size, ErrInputsChanged))
		}
		mode, err := binary.ReadUvarint(reader)
		if err != nil || mode > uint64(^fs.FileMode(0)) {
			return watch.Snapshot{}, errors.Join(err, compressed.Close(),
				fmt.Errorf("invalid retained input mode %d: %w", mode, ErrInputsChanged))
		}
		entry.Mode = fs.FileMode(mode)
		modifiedSeconds, err := binary.ReadVarint(reader)
		if err != nil {
			return watch.Snapshot{}, errors.Join(err, compressed.Close(), ErrInputsChanged)
		}
		modifiedNanoseconds, err := binary.ReadVarint(reader)
		if err != nil || modifiedNanoseconds < 0 || modifiedNanoseconds >= int64(time.Second) {
			return watch.Snapshot{}, errors.Join(err, compressed.Close(),
				fmt.Errorf("invalid retained input modification nanoseconds %d: %w", modifiedNanoseconds, ErrInputsChanged))
		}
		entry.Modified = time.Unix(modifiedSeconds, modifiedNanoseconds)
		header, err := binary.ReadVarint(reader)
		if err != nil || header < 0 || uint64(header) > uint64(^uint(0)>>1) {
			return watch.Snapshot{}, errors.Join(err, compressed.Close(),
				fmt.Errorf("invalid retained input header %d: %w", header, ErrInputsChanged))
		}
		entry.HeaderBytes = int(header)
		name := string(path)
		if _, duplicate := entries[name]; duplicate {
			return watch.Snapshot{}, errors.Join(fmt.Errorf("duplicate retained input %q", name), compressed.Close())
		}
		entries[name] = entry
	}
	if _, readErr := reader.ReadByte(); !errors.Is(readErr, io.EOF) || limited.N == 0 {
		return watch.Snapshot{}, errors.Join(readErr, compressed.Close(),
			fmt.Errorf("invalid retained input trailer: %w", ErrInputsChanged))
	}
	if err := compressed.Close(); err != nil {
		return watch.Snapshot{}, err
	}
	snapshot := watch.Snapshot{Entries: entries, Revision: witness.revision, Bytes: witness.inputBytes,
		HashedBytes: witness.inputHashedBytes, HasAliases: witness.inputAliases}
	return watch.PrepareReuse(witness.options, snapshot), nil
}
