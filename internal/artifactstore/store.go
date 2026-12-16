// Package artifactstore keeps semantic package artifacts and checkout roots
// in one daemon-owned SQLite database for persistent indexed analysis.
//
// Payloads are immutable and stored under their artifact key. A root names
// the payloads one checkout snapshot needs, and it is published only after
// every payload it names was committed, so a crash between the two leaves
// the previous root. The store does not interpret payloads or prove that
// they are current; the semantic artifact format and the caller's freshness
// checks do.
package artifactstore

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	// Registers the pure-Go "sqlite" driver selected by the storage study.
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/go-extras/goplsd/internal/filelock"
)

// schemaVersion changes with any change to the tables below. A database of
// another schema is refused, never migrated in place.
const schemaVersion = "2"

var (
	// ErrOwned reports that another open store holds the database.
	ErrOwned = errors.New("the artifact store is owned by another process")
	// ErrNotFound reports a missing payload or root.
	ErrNotFound = errors.New("the artifact store has no such entry")
	// ErrIncompatible reports a database of another schema or namespace.
	ErrIncompatible = errors.New("the artifact store was written for another schema or namespace")
	// ErrMissingArtifact reports a root that names a payload the store does
	// not hold. The previous root is kept.
	ErrMissingArtifact = errors.New("the root names an artifact the store does not hold")
	// ErrFull reports payloads that do not fit the byte limit even after the
	// store removed every payload it may. Nothing was written.
	ErrFull = errors.New("the artifact store limit leaves no room for these artifacts")

	errNotPrivate = errors.New("the artifact store path is not private to its owner")
)

// metaTable is created and checked before the rest of the schema, so a
// database of another schema is refused before its tables are touched.
const metaTable = `CREATE TABLE IF NOT EXISTS meta(name TEXT PRIMARY KEY, value TEXT NOT NULL) STRICT`

// artifact_use keeps each payload's size and when it was last saved or read,
// in Unix seconds. It is a table of its own because SQLite rewrites a whole
// row on update, payload included, and reads past a large payload to reach
// the columns after it.
var schema = []string{
	`CREATE TABLE IF NOT EXISTS artifacts(key TEXT PRIMARY KEY, payload BLOB NOT NULL) STRICT`,
	`CREATE TABLE IF NOT EXISTS artifact_use(
		key TEXT PRIMARY KEY REFERENCES artifacts(key) ON DELETE CASCADE,
		size INTEGER NOT NULL, used INTEGER NOT NULL) STRICT, WITHOUT ROWID`,
	`CREATE INDEX IF NOT EXISTS artifact_use_used ON artifact_use(used, key)`,
	`CREATE TABLE IF NOT EXISTS roots(name TEXT PRIMARY KEY, generation INTEGER NOT NULL, manifest BLOB NOT NULL) STRICT`,
	`CREATE TABLE IF NOT EXISTS root_artifacts(
		root TEXT NOT NULL REFERENCES roots(name) ON DELETE CASCADE,
		key TEXT NOT NULL REFERENCES artifacts(key),
		PRIMARY KEY (root, key)) STRICT, WITHOUT ROWID`,
	`CREATE INDEX IF NOT EXISTS root_artifacts_key ON root_artifacts(key)`,
}

// storeName matches the file name of a namespace's database without its
// extension.
var storeName = regexp.MustCompile(`^artifacts-[0-9a-f]{16}$`)

// A read can outlive the snapshot that supplied its key. Keeping thousands
// of digest strings from independent allocations pins otherwise empty pages
// until the next write or Close. Store those bytes in the map itself. The
// store also accepts arbitrary keys, including empty and binary strings.
type readKey struct {
	digest [64]byte
	other  string
	inline bool
}

func pendingKey(key string) readKey {
	var k readKey
	if len(key) == len(k.digest) {
		copy(k.digest[:], key)
		k.inline = true
	} else {
		k.other = key
	}
	return k
}

func (k readKey) name() string {
	if k.inline {
		return string(k.digest[:])
	}
	return k.other
}

// Store is one open database. Its methods are safe for concurrent use.
// Reads run concurrently with each other and with one writer.
type Store struct {
	db   *sql.DB
	lock *os.File
	// dir is the store directory, and base the path of this namespace's
	// files without their extension.
	dir, base string
	// maxBytes caps the payload bytes PutArtifacts keeps; zero means no
	// cap. It is guarded by write.
	maxBytes int64

	// read holds the keys read since their use was last recorded, with the
	// time of the latest read. Reads do not write; the next write
	// transaction or Close records them.
	readMu sync.Mutex
	read   map[readKey]int64
	// write serializes write transactions. SQLite allows one writer, and a
	// deferred transaction that upgrades to a write can fail at once
	// instead of waiting for another writer.
	write sync.Mutex
}

// Root is the published state of one named checkout snapshot.
type Root struct {
	Generation int64
	Manifest   []byte
	// Keys are the payloads the root needs, in ascending order.
	Keys []string
}

// Open opens or creates the store for namespace in dir. The namespace must
// identify the build that writes the payloads: each namespace has its own
// database, so a store never reads payloads that another build wrote. dir
// must be an existing directory private to the current user. Only one open
// store may own a database; another Open returns ErrOwned until it closes.
func Open(ctx context.Context, dir, namespace string) (_ *Store, err error) {
	if namespace == "" {
		return nil, errors.New("the artifact store needs a namespace")
	}
	if !filepath.IsAbs(dir) || strings.ContainsAny(dir, "?#") {
		return nil, errors.New("the artifact store directory must be an absolute path without '?' or '#'")
	}
	if err := checkPrivateDirectory(dir); err != nil {
		return nil, fmt.Errorf("check artifact store directory: %w", err)
	}
	sum := sha256.Sum256([]byte(namespace))
	base := filepath.Join(dir, "artifacts-"+hex.EncodeToString(sum[:8]))
	lock, err := openPrivateFile(base + ".lock")
	if err != nil {
		return nil, fmt.Errorf("open artifact store lock: %w", err)
	}
	acquired, err := filelock.TryLock(lock)
	if err != nil || !acquired {
		return nil, errors.Join(lockError(err), lock.Close())
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, filelock.Unlock(lock), lock.Close())
		}
	}()
	// The lock file's modification time records when the namespace was
	// last opened, for PruneNamespaces.
	now := clock()
	if err := os.Chtimes(base+".lock", now, now); err != nil {
		return nil, fmt.Errorf("record artifact store use: %w", err)
	}
	// SQLite gives the journal files the permissions of the database file,
	// so create it private before SQLite opens it.
	file, err := openPrivateFile(base + ".db")
	if err != nil {
		return nil, fmt.Errorf("create artifact store database: %w", err)
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	// _txlock=immediate makes every transaction that is not read-only take
	// the write lock when it begins. SQLite does not call the busy handler
	// when a reader upgrades to a writer, and in WAL mode a reader may hold
	// the write lock briefly while it recovers the index header, so a write
	// transaction that read first could fail at once with SQLITE_BUSY.
	// journal_size_limit truncates the WAL to 64 MiB when SQLite resets it,
	// so one large save does not leave a large journal behind. While a
	// reader holds an old snapshot the WAL cannot be reset and may grow.
	db, err := sql.Open("sqlite", base+".db?_busy_timeout=10000&_journal_mode=WAL&_synchronous=FULL&_foreign_keys=1"+
		"&_txlock=immediate&_pragma=journal_size_limit(67108864)")
	if err != nil {
		return nil, err
	}
	store := &Store{db: db, lock: lock, dir: dir, base: base, read: map[readKey]int64{}}
	if err := store.init(ctx, namespace); err != nil {
		return nil, errors.Join(classifyStoreOpenError(dir, err), db.Close())
	}
	return store, nil
}

func lockError(err error) error {
	if err != nil {
		return fmt.Errorf("lock artifact store: %w", err)
	}
	return ErrOwned
}

// StorageFailure reports whether err says that the file system has no room
// for the store, rather than a refusal such as ErrOwned or ErrIncompatible
// or another I/O error. It covers the errors observed on a full file
// system: the platform's disk-full and quota errors from a file operation
// (fullFileSystem), SQLITE_FULL when a write cannot grow a file, and
// SQLITE_IOERR_SHMSIZE when SQLite cannot allocate the WAL index of a
// database it opens. On Windows and macOS, Open can add a native
// disk-full cause to an ambiguous SQLite error after checking the volume.
func StorageFailure(err error) bool {
	for _, full := range fullFileSystem {
		if errors.Is(err, full) {
			return true
		}
	}
	if failure, ok := errors.AsType[*sqlite.Error](err); ok {
		code := failure.Code()
		return code&0xff == sqlite3.SQLITE_FULL || code == sqlite3.SQLITE_IOERR_SHMSIZE
	}
	return false
}

func (s *Store) init(ctx context.Context, namespace string) error {
	return s.update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, metaTable); err != nil {
			return fmt.Errorf("create artifact store schema: %w", err)
		}
		for name, want := range map[string]string{"schema": schemaVersion, "namespace": namespace} {
			var got string
			err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE name = ?`, name).Scan(&got)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				if _, err := tx.ExecContext(ctx, `INSERT INTO meta(name, value) VALUES (?, ?)`, name, want); err != nil {
					return err
				}
			case err != nil:
				return err
			case got != want:
				return ErrIncompatible
			}
		}
		for _, statement := range schema {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("create artifact store schema: %w", err)
			}
		}
		return nil
	})
}

// update runs fn in one write transaction and commits it only if fn
// succeeds.
func (s *Store) update(ctx context.Context, fn func(*sql.Tx) error) (err error) {
	s.write.Lock()
	defer s.write.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return errors.Join(err, tx.Rollback())
	}
	return tx.Commit()
}

// PutArtifacts commits all payloads in one transaction. A payload is
// immutable: an existing key keeps its first payload. The caller keeps
// ownership of payloads.
func (s *Store) PutArtifacts(ctx context.Context, payloads map[string][]byte) error {
	if len(payloads) == 0 {
		return nil
	}
	keys := make([]string, 0, len(payloads))
	for key := range payloads {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	read := s.takeReads()
	now := clock().Unix()
	err := s.update(ctx, func(tx *sql.Tx) error {
		// Recorded first, so the room made below goes by the latest use.
		if err := recordReads(ctx, tx, read); err != nil {
			return err
		}
		if err := s.makeRoom(ctx, tx, keys, payloads); err != nil {
			return err
		}
		insert, err := tx.PrepareContext(ctx, `INSERT INTO artifacts(key, payload) VALUES (?, ?) ON CONFLICT(key) DO NOTHING`)
		if err != nil {
			return err
		}
		use, err := tx.PrepareContext(ctx, `INSERT INTO artifact_use(key, size, used) VALUES (?, ?, ?)
			ON CONFLICT(key) DO UPDATE SET used = max(used, excluded.used)`)
		if err != nil {
			return errors.Join(err, insert.Close())
		}
		closeAll := func(err error) error { return errors.Join(err, insert.Close(), use.Close()) }
		for _, key := range keys {
			if key == "" {
				return closeAll(errors.New("an artifact needs a key"))
			}
			if _, err := insert.ExecContext(ctx, key, payloads[key]); err != nil {
				return closeAll(fmt.Errorf("store artifact: %w", err))
			}
			if _, err := use.ExecContext(ctx, key, len(payloads[key]), now); err != nil {
				return closeAll(fmt.Errorf("record artifact use: %w", err))
			}
		}
		return closeAll(nil)
	})
	if err != nil {
		s.returnReads(read)
	}
	return err
}

// SetMaxBytes caps the payload bytes the store keeps; zero removes the cap.
// To make room, PutArtifacts removes the payloads used longest ago that no
// root names and that it is not writing.
func (s *Store) SetMaxBytes(maxBytes int64) {
	s.write.Lock()
	defer s.write.Unlock()
	s.maxBytes = max(maxBytes, 0)
}

// makeRoom removes payloads until the new ones among payloads fit the cap,
// or returns ErrFull.
func (s *Store) makeRoom(ctx context.Context, tx *sql.Tx, keys []string, payloads map[string][]byte) error {
	if s.maxBytes == 0 {
		return nil
	}
	writing := make(map[string]bool, len(keys))
	var incoming int64
	for _, key := range keys {
		writing[key] = true
		var present int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM artifacts WHERE key = ?`, key).Scan(&present)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			incoming += int64(len(payloads[key]))
		case err != nil:
			return err
		}
	}
	if incoming == 0 {
		return nil
	}
	if incoming > s.maxBytes {
		return ErrFull
	}
	result, err := evict(ctx, tx, math.MinInt64, s.maxBytes-incoming, writing)
	if err != nil {
		return err
	}
	if result.KeptBytes > s.maxBytes-incoming {
		return ErrFull
	}
	return nil
}

// takeReads removes and returns the keys read since their use was last
// recorded.
func (s *Store) takeReads() map[readKey]int64 {
	s.readMu.Lock()
	defer s.readMu.Unlock()
	read := s.read
	s.read = make(map[readKey]int64, len(read))
	return read
}

// returnReads keeps reads whose use a failed transaction did not record.
func (s *Store) returnReads(read map[readKey]int64) {
	s.readMu.Lock()
	defer s.readMu.Unlock()
	for key, at := range read {
		s.read[key] = max(s.read[key], at)
	}
}

// recordReads marks each key as used at the time of its latest read.
func recordReads(ctx context.Context, tx *sql.Tx, read map[readKey]int64) error {
	if len(read) == 0 {
		return nil
	}
	statement, err := tx.PrepareContext(ctx, `UPDATE artifact_use SET used = max(used, ?) WHERE key = ?`)
	if err != nil {
		return err
	}
	for key, at := range read {
		if _, err := statement.ExecContext(ctx, at, key.name()); err != nil {
			return errors.Join(fmt.Errorf("record artifact use: %w", err), statement.Close())
		}
	}
	return statement.Close()
}

// Artifact returns a copy of the payload stored under key, or ErrNotFound.
func (s *Store) Artifact(ctx context.Context, key string) ([]byte, error) {
	var payload []byte
	err := s.db.QueryRowContext(ctx, `SELECT payload FROM artifacts WHERE key = ?`, key).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("read artifact: %w", err)
	}
	s.readMu.Lock()
	// The latest read wins even if the clock stepped back since.
	k := pendingKey(key)
	s.read[k] = max(s.read[k], clock().Unix())
	s.readMu.Unlock()
	return payload, nil
}

// RemoveArtifact removes the payload stored under key, unless a root names
// it, so a later PutArtifacts can store the key again. It reports whether
// a payload was removed.
func (s *Store) RemoveArtifact(ctx context.Context, key string) (bool, error) {
	var removed int64
	err := s.update(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `DELETE FROM artifacts
			WHERE key = ? AND key NOT IN (SELECT key FROM root_artifacts)`, key)
		if err != nil {
			return fmt.Errorf("remove artifact: %w", err)
		}
		removed, err = result.RowsAffected()
		return err
	})
	return removed > 0, err
}

// PruneResult reports what a prune removed and what stays. KeptBytes counts
// payload bytes; FileBytes is the database and its WAL on disk when the
// prune ends, which do not shrink when payloads go, because SQLite reuses
// freed pages.
type PruneResult struct {
	Removed      int
	RemovedBytes int64
	KeptBytes    int64
	FileBytes    int64
}

// PrunePayloads removes the payloads not saved or read within maxAge, and
// then, while the payloads exceed maxBytes, those used longest ago. A
// payload a root names stays.
func (s *Store) PrunePayloads(ctx context.Context, maxAge time.Duration, maxBytes int64) (PruneResult, error) {
	if maxAge <= 0 || maxBytes <= 0 {
		return PruneResult{}, errors.New("the artifact store limits must be positive")
	}
	read := s.takeReads()
	cutoff := clock().Add(-maxAge).Unix()
	var result PruneResult
	err := s.update(ctx, func(tx *sql.Tx) (err error) {
		if err := recordReads(ctx, tx, read); err != nil {
			return err
		}
		result, err = evict(ctx, tx, cutoff, maxBytes, nil)
		return err
	})
	if err != nil {
		s.returnReads(read)
		return PruneResult{}, err
	}
	for _, suffix := range []string{".db", ".db-wal"} {
		info, err := os.Stat(s.base + suffix)
		if err == nil {
			result.FileBytes += info.Size()
		} else if !errors.Is(err, fs.ErrNotExist) {
			return result, err
		}
	}
	return result, nil
}

// evict removes payloads, least recently used first, that no root names and
// that are not in keep, while they were used before cutoff or the payloads
// exceed maxBytes. KeptBytes in the result counts every payload that stays.
func evict(ctx context.Context, tx *sql.Tx, cutoff, maxBytes int64, keep map[string]bool) (PruneResult, error) {
	var result PruneResult
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(sum(size), 0) FROM artifact_use`).Scan(&result.KeptBytes); err != nil {
		return PruneResult{}, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT key, size, used FROM artifact_use
		WHERE key NOT IN (SELECT key FROM root_artifacts) ORDER BY used, key`)
	if err != nil {
		return PruneResult{}, err
	}
	type candidate struct {
		key  string
		size int64
	}
	var remove []candidate
	for rows.Next() {
		var c candidate
		var used int64
		if err := rows.Scan(&c.key, &c.size, &used); err != nil {
			return PruneResult{}, errors.Join(err, rows.Close())
		}
		if keep[c.key] {
			continue
		}
		// Candidates come least recently used first, so the first one within
		// both limits ends the removal.
		if used >= cutoff && result.KeptBytes <= maxBytes {
			break
		}
		remove = append(remove, c)
		result.KeptBytes -= c.size
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return PruneResult{}, err
	}
	statement, err := tx.PrepareContext(ctx, `DELETE FROM artifacts WHERE key = ?`)
	if err != nil {
		return PruneResult{}, err
	}
	for _, c := range remove {
		if _, err := statement.ExecContext(ctx, c.key); err != nil {
			return PruneResult{}, errors.Join(fmt.Errorf("remove artifact: %w", err), statement.Close())
		}
		result.Removed++
		result.RemovedBytes += c.size
	}
	return result, statement.Close()
}

// PublishRoot replaces the root called name with manifest and the payloads it
// needs, and returns its new generation. Every key must already be committed;
// otherwise it returns ErrMissingArtifact and the previous root stays.
func (s *Store) PublishRoot(ctx context.Context, name string, manifest []byte, keys []string) (int64, error) {
	if name == "" {
		return 0, errors.New("a root needs a name")
	}
	keys = slices.Compact(slices.Sorted(slices.Values(keys)))
	var generation int64
	err := s.update(ctx, func(tx *sql.Tx) error {
		for _, key := range keys {
			var present int
			err := tx.QueryRowContext(ctx, `SELECT 1 FROM artifacts WHERE key = ?`, key).Scan(&present)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrMissingArtifact
			}
			if err != nil {
				return err
			}
		}
		err := tx.QueryRowContext(ctx, `SELECT generation FROM roots WHERE name = ?`, name).Scan(&generation)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		generation++
		if _, err := tx.ExecContext(ctx, `INSERT INTO roots(name, generation, manifest) VALUES (?, ?, ?)
			ON CONFLICT(name) DO UPDATE SET generation = excluded.generation, manifest = excluded.manifest`,
			name, generation, manifest); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM root_artifacts WHERE root = ?`, name); err != nil {
			return err
		}
		for _, key := range keys {
			if _, err := tx.ExecContext(ctx, `INSERT INTO root_artifacts(root, key) VALUES (?, ?)`, name, key); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("publish artifact store root: %w", err)
	}
	return generation, nil
}

// Root returns the published root called name, or ErrNotFound.
func (s *Store) Root(ctx context.Context, name string) (result Root, err error) {
	// One read transaction sees one committed root and its keys. It must be
	// read-only, or it would take the write lock.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Root{}, err
	}
	defer func() { err = errors.Join(err, tx.Rollback()) }()
	err = tx.QueryRowContext(ctx, `SELECT generation, manifest FROM roots WHERE name = ?`, name).
		Scan(&result.Generation, &result.Manifest)
	if errors.Is(err, sql.ErrNoRows) {
		return Root{}, ErrNotFound
	}
	if err != nil {
		return Root{}, fmt.Errorf("read artifact store root: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT key FROM root_artifacts WHERE root = ? ORDER BY key`, name)
	if err != nil {
		return Root{}, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return Root{}, err
		}
		result.Keys = append(result.Keys, key)
	}
	if err := rows.Err(); err != nil {
		return Root{}, err
	}
	return result, nil
}

// PruneNamespaces removes the databases of other namespaces in the store's
// directory, except those another open store holds and the keep most
// recently opened of the rest. Without it, the database of every build that
// ever used the directory would stay on disk. It returns the removed
// databases and keeps going after an error.
//
// A namespace's lock file stays, and so does a database whose lock cannot
// be taken or whose journal cannot be checkpointed. Removing a lock file
// while another process has it open but not yet locked could give two
// processes the same database.
func (s *Store) PruneNamespaces(ctx context.Context, keep int) (removed []string, err error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	type namespace struct {
		base   string
		opened time.Time
	}
	var others []namespace
	var errs []error
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".lock")
		base := filepath.Join(s.dir, name)
		if !ok || !storeName.MatchString(name) || base == s.base {
			continue
		}
		info, err := entry.Info()
		if err == nil {
			// A namespace without a database holds nothing to keep or remove.
			_, err = os.Lstat(base + ".db")
		}
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		others = append(others, namespace{base: base, opened: info.ModTime()})
	}
	slices.SortFunc(others, func(a, b namespace) int {
		return cmp.Or(b.opened.Compare(a.opened), strings.Compare(a.base, b.base))
	})
	for _, other := range others {
		gone, err := pruneNamespace(ctx, other.base, other.opened, &keep)
		if err != nil {
			errs = append(errs, fmt.Errorf("prune %s: %w", filepath.Base(other.base), err))
		}
		if gone {
			removed = append(removed, other.base+".db")
		}
	}
	return removed, errors.Join(errs...)
}

// pruneNamespace removes the database of one unused namespace once keep
// other unused namespaces have been kept. opened is the namespace's last
// opening as listed.
func pruneNamespace(ctx context.Context, base string, opened time.Time, keep *int) (gone bool, err error) {
	lock, err := openPrivateFile(base + ".lock")
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	acquired, err := filelock.TryLock(lock)
	if err != nil || !acquired {
		// Another open store uses this namespace.
		return false, err
	}
	defer func() { err = errors.Join(err, filelock.Unlock(lock)) }()
	if info, err := lock.Stat(); err != nil || !info.ModTime().Equal(opened) {
		// Opened since it was listed, so its rank is stale: keep it until
		// the next prune.
		return false, err
	}
	if *keep > 0 {
		*keep--
		return false, nil
	}
	// SQLite follows a symbolic link and creates a missing file, so the
	// checkpoint below could reach a database outside the store.
	if info, err := os.Lstat(base + ".db"); err != nil || !info.Mode().IsRegular() {
		return false, cmp.Or(err, errors.New("the database is not a regular file"))
	}
	// A WAL left by a killed owner holds committed transactions, and an
	// interrupted checkpoint leaves the database incomplete without it.
	// Checkpointing first makes the database whole on its own, so a removal
	// that stops partway cannot leave a damaged database behind.
	if err := checkpoint(ctx, base+".db"); err != nil {
		return false, err
	}
	// The journal goes first: SQLite could replay a stale WAL into a new
	// database created at the same path.
	for _, suffix := range []string{"-wal", "-shm", ""} {
		if err := os.Remove(base + ".db" + suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
	}
	return true, nil
}

// checkpoint moves a database's WAL into the database and truncates it.
func checkpoint(ctx context.Context, path string) (err error) {
	db, err := sql.Open("sqlite", path+"?_busy_timeout=1000")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	var busy, frames, moved int
	if err := db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &frames, &moved); err != nil {
		return fmt.Errorf("checkpoint: %w", err)
	}
	if busy != 0 {
		return errors.New("checkpoint: the database is busy")
	}
	return nil
}

// Close records the use of the payloads read since the last write, closes
// the database, and releases ownership. Its error does not leave the store
// open.
func (s *Store) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var recorded error
	if read := s.takeReads(); len(read) > 0 {
		recorded = s.update(ctx, func(tx *sql.Tx) error { return recordReads(ctx, tx, read) })
	}
	return errors.Join(recorded, s.db.Close(), filelock.Unlock(s.lock), s.lock.Close())
}

// clock is time.Now, replaced in tests to open stores at chosen times.
var clock = time.Now
