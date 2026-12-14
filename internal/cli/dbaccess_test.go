package cli

import (
	"testing"

	"github.com/paranoidi/fileindex/db"
	"github.com/paranoidi/fileindex/internal/dbaccess"
)

// dirByPath is the id of the dir at path, for tests that seed or check rows by id.
func dirByPath(d *db.DB, path string) (*int64, bool, error) {
	id, found, err := dbaccess.DirID(d, path)
	if err != nil || !found {
		return nil, false, err
	}
	return &id, true, nil
}

// createPath records the dir at path and returns its id.
func createPath(t testing.TB, d *db.DB, path string) *int64 {
	t.Helper()
	if err := d.RecordDirs([]string{path}); err != nil {
		t.Fatal(err)
	}
	id, found, err := dirByPath(d, path)
	if err != nil || !found {
		t.Fatalf("dir %s: %v, %v", path, found, err)
	}
	return id
}
