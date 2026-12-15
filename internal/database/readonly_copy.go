package database

import (
	"database/sql"
	"os"
	"path/filepath"
)

// openReadOnlyForTool opens an archive file without modifying its directory.
// A live WAL cannot be read through immutable=1, and mode=ro creates a -shm
// sidecar beside the source; copy the DB+WAL into a temp directory and read the
// copy instead. With no live WAL, immutable=1 is safe and cheapest.
func openReadOnlyForTool(path string) (*sql.DB, func(), error) {
	cleanup := func() {}
	if info, err := os.Stat(path + "-wal"); err == nil && info.Size() > 0 {
		dir, err := os.MkdirTemp("", "mgt-readonly-*")
		if err != nil {
			return nil, cleanup, err
		}
		cleanup = func() { _ = os.RemoveAll(dir) }
		copyPath := filepath.Join(dir, filepath.Base(path))
		if err := copyFile(path, copyPath); err != nil {
			cleanup()
			return nil, func() {}, err
		}
		if err := copyFile(path+"-wal", copyPath+"-wal"); err != nil {
			cleanup()
			return nil, func() {}, err
		}
		db, err := sql.Open("sqlite", ReadOnlyDSN(copyPath))
		if err != nil {
			cleanup()
			return nil, func() {}, err
		}
		db.SetMaxOpenConns(1)
		return db, func() {
			_ = db.Close()
			cleanup()
		}, nil
	}
	db, err := sql.Open("sqlite", ImmutableDSN(path))
	if err != nil {
		return nil, cleanup, err
	}
	db.SetMaxOpenConns(1)
	return db, func() { _ = db.Close() }, nil
}
