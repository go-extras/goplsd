package artifactstore

import (
	"errors"
	"os"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// APFS can refuse to create SQLite's WAL files while statfs still reports
// available blocks. Confirm the failure in the same private directory.
func classifyStoreOpenError(dir string, err error) error {
	failure, ok := errors.AsType[*sqlite.Error](err)
	if !ok || (failure.Code() != sqlite3.SQLITE_IOERR_SHMOPEN && failure.Code() != sqlite3.SQLITE_CANTOPEN) {
		return err
	}
	probe, probeErr := os.CreateTemp(dir, ".goplsd-space-probe-")
	if probeErr != nil {
		return errors.Join(err, probeErr)
	}
	return errors.Join(err, probe.Close(), os.Remove(probe.Name())) // #nosec G703 -- this invocation created the probe in the private store directory.
}
