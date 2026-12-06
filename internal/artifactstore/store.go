// Package artifactstore keeps semantic package artifacts and checkout roots
// in one daemon-owned SQLite database. It is the experimental store of the
// #122 prototype; the service uses it only with
// serve --experimental-artifact-store.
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
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	// Registers the pure-Go "sqlite" driver selected by the storage study.
	_ "modernc.org/sqlite"

	"github.com/go-extras/goplsd/internal/filelock"
)

// schemaVersion changes with any change to the tables below. A database of
// another schema is refused, never migrated in place.
const schemaVersion = "1"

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

	errNotPrivate = errors.New("the artifact store path is not private to its owner")
)

var schema = []string{
	`CREATE TABLE IF NOT EXISTS meta(name TEXT PRIMARY KEY, value TEXT NOT NULL) STRICT`,
	`CREATE TABLE IF NOT EXISTS artifacts(key TEXT PRIMARY KEY, payload BLOB NOT NULL) STRICT`,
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

// Store is one open database. Its methods are safe for concurrent use.
// Reads run concurrently with each other and with one writer.
type Store struct {
	db   *sql.DB
	lock *os.File
	// dir is the store directory, and base the path of this namespace's
	// files without their extension.
	dir, base string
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
	now := time.Now()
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
	db, err := sql.Open("sqlite", base+".db?_busy_timeout=10000&_journal_mode=WAL&_synchronous=FULL&_foreign_keys=1&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	store := &Store{db: db, lock: lock, dir: dir, base: base}
	if err := store.init(ctx, namespace); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return store, nil
}

func lockError(err error) error {
	if err != nil {
		return fmt.Errorf("lock artifact store: %w", err)
	}
	return ErrOwned
}

func (s *Store) init(ctx context.Context, namespace string) error {
	return s.update(ctx, func(tx *sql.Tx) error {
		for _, statement := range schema {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("create artifact store schema: %w", err)
			}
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
	return s.update(ctx, func(tx *sql.Tx) error {
		statement, err := tx.PrepareContext(ctx, `INSERT INTO artifacts(key, payload) VALUES (?, ?) ON CONFLICT(key) DO NOTHING`)
		if err != nil {
			return err
		}
		for _, key := range keys {
			if key == "" {
				return errors.Join(errors.New("an artifact needs a key"), statement.Close())
			}
			if _, err := statement.ExecContext(ctx, key, payloads[key]); err != nil {
				return errors.Join(fmt.Errorf("store artifact: %w", err), statement.Close())
			}
		}
		return statement.Close()
	})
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
	return payload, nil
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

// Close closes the database and releases ownership.
func (s *Store) Close() error {
	return errors.Join(s.db.Close(), filelock.Unlock(s.lock), s.lock.Close())
}
