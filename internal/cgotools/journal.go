package cgotools

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/go-extras/goplsd/internal/safefs"
)

const (
	maxRecords       = 128
	incompleteRecord = "incomplete"
)

var errIncomplete = errors.New("incomplete cgo tool observation")

func recordObservation(directory string, observation any, limit int) (resultErr error) {
	root, err := safefs.OpenRoot(directory)
	if err != nil {
		return err
	}
	defer func() {
		if resultErr != nil && !errors.Is(resultErr, errIncomplete) {
			// A failed append cannot leave a previously complete journal
			// usable. Keep the marker until the owning cache is replaced.
			resultErr = errors.Join(resultErr, mark(root, incompleteRecord))
		}
		resultErr = errors.Join(resultErr, root.Close())
	}()
	data, err := json.Marshal(observation)
	if err != nil || len(data) > limit {
		return errors.New("cgo tool observation exceeds its limit")
	}
	name := recordName(data)
	entries, err := recordNames(root)
	if err != nil || slices.Contains(entries, name) {
		return err
	}
	if len(entries) >= maxRecords {
		return errors.New("too many cgo tool observations")
	}
	return writeJournalRecord(root, name, data)
}

func writeJournalRecord(root *os.Root, name string, data []byte) error {
	temporary := "writing-" + rand.Text()
	file, err := root.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return errors.Join(err, root.Remove(temporary))
	}
	if err := root.Rename(temporary, name); err != nil {
		return errors.Join(err, root.Remove(temporary))
	}
	return nil
}

// Mark the first use before starting the tool. A compiler can still be
// running, or pass through without publishing a dependency record.
func markUsed(directory string) error {
	root, err := safefs.OpenRoot(directory)
	if err != nil {
		return err
	}
	return errors.Join(mark(root, "used"), root.Close())
}

func mark(root *os.Root, name string) error {
	marker, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return marker.Close()
}

// JournalUnused reports whether an adapter's private journal is still
// empty. A missing or unreadable journal cannot prove the tool was never used.
func JournalUnused(directory string) (unused bool) {
	root, err := safefs.OpenRoot(directory)
	if err != nil {
		return false
	}
	defer func() { unused = root.Close() == nil && unused }()
	dir, err := root.Open(".")
	if err != nil {
		return false
	}
	names, err := dir.Readdirnames(1)
	return dir.Close() == nil && len(names) == 0 && errors.Is(err, io.EOF)
}

func recordName(data []byte) string { return fmt.Sprintf("%x.json", sha256.Sum256(data)) }

func recordNames(root *os.Root) ([]string, error) {
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	entries, readErr := dir.ReadDir(2*maxRecords + 1)
	if errors.Is(readErr, io.EOF) {
		readErr = nil
	}
	if err := errors.Join(readErr, dir.Close()); err != nil {
		return nil, err
	}
	if len(entries) > 2*maxRecords {
		return nil, errors.New("too many cgo tool observation files")
	}
	var names []string
	for _, entry := range entries {
		if entry.Name() == incompleteRecord {
			return nil, errIncomplete
		}
		if strings.HasSuffix(entry.Name(), ".json") {
			names = append(names, entry.Name())
		}
	}
	if len(names) > maxRecords {
		return nil, errors.New("too many cgo tool observations")
	}
	slices.Sort(names)
	return names, nil
}

// verifyJournal proves a stable, complete set of observations. If the owner
// appends a record during the proof, check the larger set once.
func verifyJournal(ctx context.Context, directory string, check func(*os.Root, []string) (bool, error)) (_ bool, resultErr error) {
	root, err := safefs.OpenRoot(directory)
	if err != nil {
		return false, err
	}
	defer func() {
		if errors.Is(resultErr, errIncomplete) {
			resultErr = nil // replacing the session gives it a new journal
		}
		resultErr = errors.Join(resultErr, root.Close())
	}()
	names, err := recordNames(root)
	if err != nil {
		return false, err
	}
	// A Go command can finish recording a compiler action during the first
	// proof. A bounded second pass checks all the inputs of the larger
	// journal, including the newly recorded action.
	for range 2 {
		current, err := check(root, names)
		if !current || err != nil {
			return false, err
		}
		after, err := recordNames(root)
		if err != nil {
			return false, err
		}
		if slices.Equal(names, after) {
			return true, nil
		}
		if len(after) <= len(names) || ctx.Err() != nil {
			return false, ctx.Err()
		}
		for _, name := range names {
			if _, kept := slices.BinarySearch(after, name); !kept {
				return false, nil
			}
		}
		names = after
	}
	return false, nil
}
