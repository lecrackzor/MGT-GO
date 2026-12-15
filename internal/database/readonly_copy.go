package database

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
)

// openReadOnlyForTool opens an archive file without modifying its directory.
// A live WAL cannot be read through immutable=1, and mode=ro creates a -shm
// sidecar beside the source; copy the DB+WAL into a temp directory and read the
// copy instead. With no live WAL, immutable=1 is safe and cheapest.
func openReadOnlyForTool(path string) (*sql.DB, func(), error) {
	cleanup := func() {}
	resolved := resolveDBPath(path)
	path = resolved
	// A hot rollback journal is the DELETE-mode counterpart of a live WAL: the
	// main file does not contain the last transaction and immutable=1 will not
	// roll it back. Refuse rather than audit a torn state.
	if info, err := os.Stat(path + "-journal"); err == nil && info.Size() > 0 {
		return nil, cleanup, fmt.Errorf("live rollback journal beside %s (%d bytes); let SQLite recover it first", path, info.Size())
	}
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
