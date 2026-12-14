package db

import (
	"database/sql"
)

// PruneBatch lets db_test lower the prune commit size.
var PruneBatch = &pruneBatch

// SetPreloadDirs lowers the dir count that makes listings read the whole dir table.
func SetPreloadDirs(n int) (restore func()) {
	old := preloadDirs
	preloadDirs = n
	return func() { preloadDirs = old }
}

// Raw access for db_test, which checks rows and the schema directly. The pool is private to
// package db, so these exist only while its tests are built.

func (d *DB) Exec(q string, args ...any) (sql.Result, error) { return d.sql.Exec(q, args...) }
func (d *DB) Query(q string, args ...any) (*sql.Rows, error) { return d.sql.Query(q, args...) }
func (d *DB) QueryRow(q string, args ...any) *sql.Row        { return d.sql.QueryRow(q, args...) }
func (d *DB) Begin() (*sql.Tx, error)                        { return d.begin() }

// DirByPath is dirByPath on d's pool.
func DirByPath(d *DB, path string) (*int64, bool, error) { return dirByPath(d.sql, path) }

// GetOrCreatePath is getOrCreatePath on d's pool.
func GetOrCreatePath(d *DB, path string) (*int64, error) { return getOrCreatePath(d.sql, path) }

// TreeIDs is treeIDs on d's pool.
func TreeIDs(d *DB, id *int64, includeSelf bool) ([]int64, error) {
	return treeIDs(d.sql, id, includeSelf)
}

// DirID resolves a dir path to its id.
func (d *DB) DirID(path string) (int64, bool, error) { return d.dirID(path) }

// Id-based forms of the exported path methods, for tests that hold ids.
func (d *DB) FilesUnderID(id int64, recursive bool) ([]Entry, error) {
	return d.filesUnder(id, recursive)
}

// GetOrCreateDir is getOrCreateDir on d's pool.
func GetOrCreateDir(d *DB, parent *int64, name string) (int64, error) {
	return getOrCreateDir(d.sql, parent, name)
}

// BuildDirPath is buildDirPath on d's pool.
func BuildDirPath(d *DB, id *int64) (string, error) { return buildDirPath(d.sql, id) }

// BuildFilePath is buildFilePath on d's pool.
func BuildFilePath(d *DB, dirID *int64, name string) (string, error) {
	return buildFilePath(d.sql, dirID, name)
}
