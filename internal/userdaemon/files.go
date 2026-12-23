package userdaemon

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/go-extras/goplsd/internal/localipc"
)

func (m *Manager) lock() (*localipc.LockFile, error) {
	return localipc.Lock(m.options.InstallDir, "installation.lock")
}

func (m *Manager) load() (installation, error) {
	var state installation
	data, err := readPrivate(filepath.Join(m.options.InstallDir, stateName), maxState)
	if err != nil {
		return state, err
	}
	return m.decodeState(data)
}

func (m *Manager) decodeState(data []byte) (installation, error) {
	var state installation
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&state); err != nil {
		return state, err
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return state, errors.New("installation state has trailing JSON")
	}
	owner, err := currentOwner()
	if err != nil {
		return state, err
	}
	if state.Schema != schemaVersion || state.Owner != owner || state.Platform != runtime.GOOS+"/"+runtime.GOARCH || state.Label != m.label() {
		return state, errors.New("installation schema, owner, platform, or location mismatch; state was retained for recovery")
	}
	if !filepath.IsAbs(state.ServiceDir) || !filepath.IsAbs(state.RuntimeDir) || !filepath.IsAbs(state.ConfigDir) || !filepath.IsAbs(state.Go) {
		return state, errors.New("invalid installation paths")
	}
	if len(state.Versions) == 0 || len(state.Versions) > 32 {
		return state, errors.New("invalid retained version count")
	}
	known := make(map[string]Snapshot)
	for _, snapshot := range state.Versions {
		if !validDigest(snapshot.ID) || !validDigest(snapshot.DaemonSHA256) || !validDigest(snapshot.BackendSHA256) || !validDigest(snapshot.ManifestSHA256) {
			return state, errors.New("invalid version digest")
		}
		if snapshot.embedded() && (snapshot.ID != snapshot.identity() ||
			snapshot.ManifestSHA256 != engineManifestDigest && !snapshot.sharePackages()) {
			return state, errors.New("invalid embedded engine version identity")
		}
		if _, ok := known[snapshot.ID]; ok {
			return state, errors.New("duplicate version identity")
		}
		known[snapshot.ID] = snapshot
	}
	active, exists := known[state.Active.ID]
	if !exists || active != state.Active {
		return state, errors.New("active version is not retained")
	}
	if state.Previous != nil {
		previous, exists := known[state.Previous.ID]
		if !exists || previous != *state.Previous {
			return state, errors.New("previous version is not retained")
		}
	}
	return state, nil
}

func (m *Manager) save(state installation) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return atomicPrivate(filepath.Join(m.options.InstallDir, stateName), append(data, '\n'))
}

func readPrivate(path string, limit int64) ([]byte, error) {
	if err := checkFile(path); err != nil {
		return nil, err
	}
	// #nosec G304 G703 -- A caller-selected owner-validated file is opened and
	// rechecked by file identity; a bounded reader rejects oversized state.
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	before, statErr := file.Stat()
	data, readErr := io.ReadAll(io.LimitReader(file, limit+1))
	closeErr := file.Close()
	// #nosec G703 -- Same validated state path, rechecked after reading.
	after, afterErr := os.Lstat(path)
	if err := errors.Join(statErr, readErr, closeErr, afterErr); err != nil {
		return nil, err
	}
	if !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) || int64(len(data)) > limit {
		return nil, errors.New("installation file changed or exceeds its bound")
	}
	return data, nil
}

func atomicPrivate(path string, data []byte) (err error) {
	if len(data) > maxState {
		return errors.New("installation state exceeds limit")
	}
	if err := prepareParent(filepath.Dir(path)); err != nil {
		return err
	}
	temporary := filepath.Join(filepath.Dir(path), ".goplsd-"+rand.Text()+".tmp")
	file, err := createPrivate(temporary)
	if err != nil {
		return err
	}
	defer func() {
		// #nosec G703 -- Removes only the unpredictable temporary file created
		// exclusively by this operation in an owner-validated directory.
		removeErr := os.Remove(temporary)
		if !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}()
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		return err
	}
	if err := replaceFile(temporary, path); err != nil {
		return err
	}
	return syncParent(filepath.Dir(path))
}

func digestFile(ctx context.Context, path string) (string, error) {
	// #nosec G304 G703 -- This explicit local executable is read, not executed;
	// callers verify build metadata and compare the resulting digest after copy.
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	count, copyErr := io.Copy(h, io.LimitReader(&contextReader{ctx: ctx, reader: file}, 300<<20+1))
	err = errors.Join(copyErr, file.Close())
	if err != nil {
		return "", err
	}
	if count > 300<<20 {
		return "", errors.New("executable exceeds 300 MiB installation bound")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r *contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

func (m *Manager) stage(ctx context.Context, snapshot Snapshot, options Options) (err error) {
	versions := filepath.Join(m.options.InstallDir, "versions")
	if err := localipc.Prepare(versions); err != nil {
		return err
	}
	destination := filepath.Join(versions, snapshot.ID)
	// #nosec G703 -- Snapshot ID is a locally generated SHA-256 component.
	if _, err := os.Lstat(destination); err == nil {
		return m.verifySnapshot(ctx, snapshot)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	temporary, err := localipc.TempDir(versions, "stage-")
	if err != nil {
		return err
	}
	// Every created file is named here; cleanup never recursively removes an
	// unrecognized file placed in the directory by another process.
	type stagedFile struct {
		source, name, digest string
		executable           bool
		content              []byte // replaces source and digest
	}
	files := []stagedFile{
		{source: options.Executable, name: "goplsd", digest: snapshot.DaemonSHA256, executable: true},
	}
	if !snapshot.embedded() {
		files = append(files,
			stagedFile{source: options.Backend, name: "gopls", digest: snapshot.BackendSHA256, executable: true},
			stagedFile{source: options.Manifest, name: "backend.json", digest: snapshot.ManifestSHA256},
		)
	}
	// This program can vouch only for the definition that it renders itself.
	// It leaves the record out if it may not read its own file.
	own, err := m.ownDigest(ctx)
	if err != nil && !errors.Is(err, os.ErrPermission) {
		return errors.Join(err, os.Remove(temporary))
	}
	if err == nil && own == snapshot.DaemonSHA256 {
		files = append(files, stagedFile{name: definitionRevisionName, content: fmt.Appendf(nil, "%d\n", definitionRevision)})
	}
	published := false
	defer func() {
		if published {
			return
		}
		for _, item := range files {
			name := item.name
			if runtime.GOOS == "windows" && item.executable {
				name += ".exe"
			}
			path := filepath.Join(temporary, name)
			if checkErr := checkFile(path); errors.Is(checkErr, os.ErrNotExist) {
				continue
			} else if checkErr != nil {
				err = errors.Join(err, checkErr)
				continue
			}
			// #nosec G703 -- Removes only this operation's explicitly named staging
			// files after verifying owner/type; unknown or replaced files remain.
			err = errors.Join(err, os.Remove(path))
		}
		// #nosec G703 -- Removes only the empty exclusively created staging
		// directory. An unexpected entry prevents removal and is retained.
		err = errors.Join(err, os.Remove(temporary))
	}()
	for _, item := range files {
		name := item.name
		if runtime.GOOS == "windows" && item.executable {
			name += ".exe"
		}
		if item.content != nil {
			if err := atomicPrivate(filepath.Join(temporary, name), item.content); err != nil {
				return fmt.Errorf("stage immutable version (retained at %s): %w", temporary, err)
			}
			continue
		}
		if err := copyVerified(ctx, item.source, filepath.Join(temporary, name), item.digest, item.executable); err != nil {
			return fmt.Errorf("stage immutable version (retained at %s): %w", temporary, err)
		}
	}
	// #nosec G703 -- Atomic publication from an owned temporary child to a
	// validated digest-named version directory in the same private parent.
	if err := os.Rename(temporary, destination); err != nil {
		return err
	}
	published = true
	return syncParent(versions)
}

func copyVerified(ctx context.Context, source, destination, expected string, executable bool) error {
	// #nosec G304 G703 -- The explicitly qualified source is streamed into an
	// exclusively created owner-only target and verified against its SHA-256.
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	output, err := createPrivate(destination)
	if err != nil {
		return errors.Join(err, input.Close())
	}
	h := sha256.New()
	count, copyErr := io.Copy(io.MultiWriter(output, h), io.LimitReader(&contextReader{ctx: ctx, reader: input}, 300<<20+1))
	if copyErr == nil && (count > 300<<20 || hex.EncodeToString(h.Sum(nil)) != expected) {
		copyErr = errors.New("source changed while staging immutable version")
	}
	if copyErr == nil {
		// Keep the source and destination open until their download policy has
		// been copied. A path replacement cannot redirect these metadata calls.
		copyErr = copyDownloadQuarantine(input, output)
	}
	err = errors.Join(copyErr, input.Close(), output.Sync(), output.Close())
	if err != nil {
		return err
	}
	if executable {
		return executableMode(destination)
	}
	return nil
}

func (m *Manager) verifySnapshot(ctx context.Context, snapshot Snapshot) error {
	files := map[string]string{"goplsd": snapshot.DaemonSHA256}
	if !snapshot.embedded() {
		files["gopls"] = snapshot.BackendSHA256
		files["backend.json"] = snapshot.ManifestSHA256
	}
	for name, expected := range files {
		path := m.binary(snapshot, name)
		if err := checkFile(path); err != nil {
			return err
		}
		digest, err := digestFile(ctx, path)
		if err != nil {
			return err
		}
		if digest != expected {
			return errors.New("immutable installed version digest mismatch")
		}
	}
	return nil
}
