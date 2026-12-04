package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	duckdb "github.com/duckdb/duckdb-go/v2"
	_ "modernc.org/sqlite"
)

type sqlStore struct {
	db                 *sql.DB
	driver, mode, root string
}

func openSQLStore(driver, mode, directory string, create bool) (store, error) {
	if create {
		if _, err := os.Stat(directory); !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%s store path already exists", driver)
		}
		if err := durableMkdirAll(directory, 0o700); err != nil {
			return nil, err
		}
	}
	path := filepath.Join(directory, "store.db")
	dsn := path
	if driver == "sqlite" {
		dsn = "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=busy_timeout(30000)"
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(8)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	value := &sqlStore{db: db, driver: driver, mode: mode, root: directory}
	if create {
		if err := value.createSchema(ctx); err != nil {
			db.Close()
			return nil, err
		}
	}
	return value, nil
}

func (s *sqlStore) createSchema(ctx context.Context) error {
	statements := []string{
		"CREATE TABLE artifacts (key VARCHAR PRIMARY KEY, payload BLOB NOT NULL)",
		"CREATE TABLE manifests (name VARCHAR PRIMARY KEY, payload BLOB NOT NULL)",
	}
	switch {
	case s.driver == "duckdb" && s.mode == "structured":
		statements = append(statements, "CREATE TABLE refs (symbol VARCHAR NOT NULL, artifact VARCHAR NOT NULL, file_id UINTEGER NOT NULL, start_line UINTEGER NOT NULL, start_column UINTEGER NOT NULL, end_line UINTEGER NOT NULL, end_column UINTEGER NOT NULL)")
	case s.driver == "duckdb" && s.mode == "artifact":
		statements = append(statements, "CREATE TABLE symbols (symbol VARCHAR NOT NULL, artifact VARCHAR NOT NULL)")
	default:
		statements = append(statements, "CREATE TABLE refs (symbol VARCHAR NOT NULL, artifact VARCHAR NOT NULL, payload BLOB NOT NULL, PRIMARY KEY(symbol, artifact))")
	}
	for _, statement := range statements {
		if _, err := s.db.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	if s.mode == "cas" {
		return durableMkdirAll(filepath.Join(s.root, "blobs"), 0o700)
	}
	return nil
}

func (s *sqlStore) casPath(key string) string {
	prefix := "00"
	if len(key) >= 2 {
		prefix = key[:2]
	}
	return filepath.Join(s.root, "blobs", prefix, key)
}

func (s *sqlStore) PutCorpus(data dataset) error {
	if s.driver == "duckdb" {
		return s.putDuckDBCorpus(data)
	}
	if s.mode == "cas" {
		for _, artifact := range data.Artifacts {
			if err := durableFile(s.casPath(artifact.Key), encodeEnvelope(artifact.Payload)); err != nil {
				return err
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	artifactStatement, err := tx.PrepareContext(ctx, "INSERT INTO artifacts(key, payload) VALUES (?, ?)")
	if err != nil {
		return err
	}
	defer artifactStatement.Close()
	var refStatement *sql.Stmt
	switch {
	case s.driver == "duckdb" && s.mode == "structured":
		refStatement, err = tx.PrepareContext(ctx, "INSERT INTO refs VALUES (?, ?, ?, ?, ?, ?, ?)")
	case s.driver == "duckdb" && s.mode == "artifact":
		refStatement, err = tx.PrepareContext(ctx, "INSERT INTO symbols VALUES (?, ?)")
	default:
		refStatement, err = tx.PrepareContext(ctx, "INSERT INTO refs(symbol, artifact, payload) VALUES (?, ?, ?)")
	}
	if err != nil {
		return err
	}
	defer refStatement.Close()
	for _, artifact := range data.Artifacts {
		payload := encodeEnvelope(artifact.Payload)
		if s.mode == "cas" {
			payload = encodeEnvelope([]byte(artifact.Key))
		}
		if _, err := artifactStatement.ExecContext(ctx, artifact.Key, payload); err != nil {
			return err
		}
		for symbol, refs := range artifact.Refs {
			switch {
			case s.driver == "duckdb" && s.mode == "structured":
				for _, ref := range refs {
					if _, err := refStatement.ExecContext(ctx, symbol, artifact.Key, ref[0], ref[1], ref[2], ref[3], ref[4]); err != nil {
						return err
					}
				}
			case s.driver == "duckdb" && s.mode == "artifact":
				if _, err := refStatement.ExecContext(ctx, symbol, artifact.Key); err != nil {
					return err
				}
			default:
				raw, err := encodeRefs(symbol, refs)
				if err != nil {
					return err
				}
				if _, err := refStatement.ExecContext(ctx, symbol, artifact.Key, encodeEnvelope(raw)); err != nil {
					return err
				}
			}
		}
	}
	for _, value := range expandedManifests(data) {
		raw, err := manifestRecord(value.Name, value.Keys)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO manifests(name, payload) VALUES (?, ?)", value.Name, raw); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if s.driver == "duckdb" {
		table := "refs"
		if s.mode == "artifact" {
			table = "symbols"
		}
		_, err = s.db.ExecContext(ctx, "CREATE INDEX symbol_lookup ON "+table+"(symbol)")
	}
	return err
}

func (s *sqlStore) putDuckDBCorpus(data dataset) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	statement, err := tx.PrepareContext(ctx, "INSERT INTO artifacts(key, payload) VALUES (?, ?)")
	if err != nil {
		tx.Rollback()
		return err
	}
	for _, artifact := range data.Artifacts {
		if _, err := statement.ExecContext(ctx, artifact.Key, encodeEnvelope(artifact.Payload)); err != nil {
			statement.Close()
			tx.Rollback()
			return err
		}
	}
	if err := statement.Close(); err != nil {
		tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	connection, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	err = connection.Raw(func(raw any) error {
		driverConnection, ok := raw.(driver.Conn)
		if !ok {
			return errors.New("DuckDB connection does not implement driver.Conn")
		}
		table := "refs"
		if s.mode == "artifact" {
			table = "symbols"
		}
		appender, err := duckdb.NewAppenderFromConn(driverConnection, "", table)
		if err != nil {
			return err
		}
		for _, artifact := range data.Artifacts {
			for symbol, refs := range artifact.Refs {
				if s.mode == "artifact" {
					if err := appender.AppendRow(symbol, artifact.Key); err != nil {
						appender.Clear()
						return err
					}
					continue
				}
				for _, ref := range refs {
					if err := appender.AppendRow(symbol, artifact.Key, int64(ref[0]), int64(ref[1]), int64(ref[2]), int64(ref[3]), int64(ref[4])); err != nil {
						appender.Clear()
						return err
					}
				}
			}
		}
		return appender.CloseWithCancel(ctx)
	})
	if closeErr := connection.Close(); err != nil || closeErr != nil {
		return errors.Join(err, closeErr)
	}
	table := "refs"
	if s.mode == "artifact" {
		table = "symbols"
	}
	if _, err := s.db.ExecContext(ctx, "CREATE INDEX symbol_lookup ON "+table+"(symbol)"); err != nil {
		return err
	}
	tx, err = s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, value := range expandedManifests(data) {
		raw, err := manifestRecord(value.Name, value.Keys)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO manifests(name, payload) VALUES (?, ?)", value.Name, raw); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *sqlStore) Artifact(key string) ([]byte, error) {
	var raw []byte
	if err := s.db.QueryRow("SELECT payload FROM artifacts WHERE key = ?", key).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errNotFound
		}
		return nil, err
	}
	payload, err := decodeEnvelope(raw)
	if err != nil {
		return nil, err
	}
	if s.mode != "cas" {
		return payload, nil
	}
	file, err := os.ReadFile(s.casPath(string(payload))) // #nosec G304 -- validated content key from the metadata DB.
	if err != nil {
		return nil, err
	}
	return decodeEnvelope(file)
}

func (s *sqlStore) Manifest(name string) ([]string, error) {
	var raw []byte
	if err := s.db.QueryRow("SELECT payload FROM manifests WHERE name = ?", name).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errNotFound
		}
		return nil, err
	}
	return decodeManifestRecord(raw)
}

func (s *sqlStore) References(symbol string) ([]span, error) {
	if s.driver == "duckdb" && s.mode == "structured" {
		rows, err := s.db.Query("SELECT file_id, start_line, start_column, end_line, end_column FROM refs WHERE symbol = ?", symbol)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var result []span
		for rows.Next() {
			var value span
			if err := rows.Scan(&value[0], &value[1], &value[2], &value[3], &value[4]); err != nil {
				return nil, err
			}
			result = append(result, value)
		}
		return result, rows.Err()
	}
	if s.driver == "duckdb" && s.mode == "artifact" {
		rows, err := s.db.Query("SELECT artifact FROM symbols WHERE symbol = ?", symbol)
		if err != nil {
			return nil, err
		}
		var keys []string
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				rows.Close()
				return nil, err
			}
			keys = append(keys, key)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
		var result []span
		for _, key := range keys {
			payload, err := s.Artifact(key)
			if err != nil {
				return nil, err
			}
			refs, err := referencesFromPayload(payload, symbol)
			if err != nil {
				return nil, err
			}
			result = append(result, refs...)
		}
		return result, nil
	}
	rows, err := s.db.Query("SELECT payload FROM refs WHERE symbol = ?", symbol)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []span
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		payload, err := decodeEnvelope(raw)
		if err != nil {
			return nil, err
		}
		refs, err := decodeRefs(payload, symbol)
		if err != nil {
			return nil, err
		}
		result = append(result, refs...)
	}
	return result, rows.Err()
}

func (s *sqlStore) PutManifest(name string, keys []string) error {
	raw, err := manifestRecord(name, keys)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM manifests WHERE name = ?", name); err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT INTO manifests(name, payload) VALUES (?, ?)", name, raw); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *sqlStore) DeleteManifest(name string) error {
	_, err := s.db.Exec("DELETE FROM manifests WHERE name = ?", name)
	return err
}

func (s *sqlStore) CorruptArtifact(key string) error {
	if s.mode == "cas" {
		return os.WriteFile(s.casPath(key), []byte("corrupt"), 0o600)
	}
	_, err := s.db.Exec("UPDATE artifacts SET payload = ? WHERE key = ?", []byte("corrupt"), key)
	return err
}

func (s *sqlStore) CrashUncommitted(name string, keys []string) {
	tx, err := s.db.Begin()
	if err != nil {
		crashStageFailure(err)
	}
	raw, err := manifestRecord(name, keys)
	if err != nil {
		crashStageFailure(err)
	}
	if _, err := tx.Exec("DELETE FROM manifests WHERE name = ?", name); err != nil {
		crashStageFailure(err)
	}
	if _, err := tx.Exec("INSERT INTO manifests(name, payload) VALUES (?, ?)", name, raw); err != nil {
		crashStageFailure(err)
	}
	os.Exit(91)
}

func (s *sqlStore) Close() error { return s.db.Close() }
