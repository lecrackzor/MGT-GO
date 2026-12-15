package database

import (
	"os"
	"path/filepath"
	"testing"
)

// R18-6: a hot rollback journal means the main file is missing the last
// transaction; immutable=1 would read torn rows.
func TestNewDBConnectionRejectsHotJournal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "chart.db")
	if err := os.WriteFile(path, []byte("not a database"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+"-journal", []byte("hot journal"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewDBConnection(path); err == nil {
		t.Fatal("NewDBConnection accepted a hot rollback journal")
	}
}
