// Package indextest seeds and inspects a fileindex database from tests, so they need neither a
// real scan nor SQL on the schema. The pool of db.DB is private; this package is the one place,
// next to db itself, that knows the table layout, so a schema change is fixed here and nowhere
// in a consumer's tests.
package indextest

import (
	"crypto/md5"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"path"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paranoidi/fileindex/db"
	"github.com/paranoidi/fileindex/internal/dbaccess"
)

// Mtime is the mtime AddFile stores; MtimeText is how the CLI shows it in the local zone.
var Mtime = time.Date(2024, 1, 2, 3, 4, 5, 0, time.Local)

const MtimeText = "2024-01-02 03:04:05"

// New returns an initialised DB in a temp dir, closed when the test ends.
func New(t testing.TB) *db.DB {
	t.Helper()
	return Init(t, filepath.Join(t.TempDir(), "index.sqlite"))
}

// Init opens and initialises the DB at p, closing it when the test ends.
func Init(t testing.TB, p string) *db.DB {
	t.Helper()
	d, err := db.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if err := d.Init(); err != nil {
		t.Fatal(err)
	}
	return d
}

// File is one hashed instance for AddFiles: the content is hashed, not stored.
type File struct {
	Path    string   // absolute
	Content string   // the content's hashes and size are recorded
	Tags    []string // content tags, made if new
}

// AddFile records content as a hashed instance at the absolute path p, creating its dirs and
// the file row (md5, sha256, sha256_sample of content; no noexif hash) as needed, with mtime
// Mtime. Returns the instance id.
func AddFile(t testing.TB, d *db.DB, p, content string) int64 {
	t.Helper()
	return AddFiles(t, d, File{Path: p, Content: content})[0]
}

// AddFiles records files in one transaction (AddFile for many, with tags); it returns their
// instance ids in order.
func AddFiles(t testing.TB, d *db.DB, files ...File) []int64 {
	t.Helper()
	tx, err := dbaccess.Write(d).Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	dirs := newDirs(tx)
	ids := make([]int64, len(files))
	for i, f := range files {
		m := md5.Sum([]byte(f.Content))
		s := sha256.Sum256([]byte(f.Content))
		s8 := sha256.Sum256([]byte(f.Content[:min(len(f.Content), 8192)]))
		sum := hex.EncodeToString(s[:])
		var fileID int64
		err := tx.QueryRow("SELECT id FROM file WHERE sha256 = ?", sum).Scan(&fileID)
		if err != nil {
			res, err := tx.Exec("INSERT INTO file (md5, sha256, sha256_sample, filesize) VALUES (?, ?, ?, ?)",
				hex.EncodeToString(m[:]), sum, hex.EncodeToString(s8[:]), len(f.Content))
			if err != nil {
				t.Fatal(err)
			}
			fileID, _ = res.LastInsertId()
		}
		ids[i] = insertInstance(t, tx, dirs, f.Path, sql.NullInt64{Int64: fileID, Valid: true}, len(f.Content))
		for _, tag := range f.Tags {
			var tagID int64
			if err := tx.QueryRow("SELECT id FROM tag WHERE name = ?", tag).Scan(&tagID); err != nil {
				res, err := tx.Exec("INSERT INTO tag (name) VALUES (?)", tag)
				if err != nil {
					t.Fatal(err)
				}
				tagID, _ = res.LastInsertId()
			}
			if _, err := tx.Exec("INSERT OR IGNORE INTO content_tag (tag_id, sha256) VALUES (?, ?)", tagID, sum); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return ids
}

// AddUnhashed records an instance of the given size that waits for its hash (no file row), at
// the absolute path p, with mtime Mtime. Returns the instance id.
func AddUnhashed(t testing.TB, d *db.DB, p string, size int) int64 {
	t.Helper()
	tx, err := dbaccess.Write(d).Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	id := insertInstance(t, tx, newDirs(tx), p, sql.NullInt64{}, size)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := d.Recount(); err != nil { // the dirs above now have a file waiting
		t.Fatal(err)
	}
	return id
}

func insertInstance(t testing.TB, tx *sql.Tx, dirs *dirs, p string, fileID sql.NullInt64, size int) int64 {
	t.Helper()
	dir, err := dirs.create(path.Dir(p))
	if err != nil {
		t.Fatal(err)
	}
	name := path.Base(p)
	res, err := tx.Exec("INSERT INTO instance (file_id, dir_id, filename, filename_lower, size, mtime) VALUES (?, ?, ?, ?, ?, ?)",
		fileID, dir, name, db.Lower(name), size, db.MtimeNanos(Mtime))
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

// MarkUnhashed turns the hashed file at p back into one waiting for its hash: the instance
// stays, its file row link goes.
func MarkUnhashed(t testing.TB, d *db.DB, p string) {
	t.Helper()
	dir, ok, err := lookupDir(dbaccess.SQL(d), path.Dir(p))
	if err != nil || !ok {
		t.Fatalf("MarkUnhashed %s: no such dir (%v)", p, err)
	}
	res, err := dbaccess.Write(d).Exec("UPDATE instance SET file_id = NULL WHERE dir_id = ? AND filename = ?", dir, path.Base(p))
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("MarkUnhashed %s: no such file", p)
	}
	if err := d.Recount(); err != nil {
		t.Fatal(err)
	}
}

// MarkSampled turns the file at p, hashed or not, into a fast-hashed one: the instance waits
// for its hash but has a sample, the one it or its file row had, else a placeholder.
func MarkSampled(t testing.TB, d *db.DB, p string) {
	t.Helper()
	dir, ok, err := lookupDir(dbaccess.SQL(d), path.Dir(p))
	if err != nil || !ok {
		t.Fatalf("MarkSampled %s: no such dir (%v)", p, err)
	}
	res, err := dbaccess.Write(d).Exec(`UPDATE instance SET file_id = NULL,
sha256_sample = COALESCE(sha256_sample, (SELECT sha256_sample FROM file WHERE id = instance.file_id), 'sample')
WHERE dir_id = ? AND filename = ?`, dir, path.Base(p))
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("MarkSampled %s: no such file", p)
	}
	if err := d.Recount(); err != nil {
		t.Fatal(err)
	}
}

// AddTag puts tag on the file or directory at p (the index's own tagging, so a file's tag
// goes on its content).
func AddTag(t testing.TB, d *db.DB, p, tag string) {
	t.Helper()
	target, err := d.IndexTagTarget(p, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddTags(target, []string{tag}); err != nil {
		t.Fatal(err)
	}
}

// SetSchemaVersion makes d report schema version v, to test how code treats a database that is
// outdated or newer than it supports.
func SetSchemaVersion(t testing.TB, d *db.DB, v int) {
	t.Helper()
	dbaccess.Exec(t, d, "DELETE FROM schema_version", fmt.Sprintf("INSERT INTO schema_version (version) VALUES (%d)", v))
}

var failures atomic.Int64

// FailOn makes every statement of kind op on table fail with "refused", by a trigger: op is
// "INSERT", "DELETE", "UPDATE" or "UPDATE OF <column>". For testing how code handles a write
// the database rejects.
func FailOn(t testing.TB, d *db.DB, table, op string) {
	t.Helper()
	dbaccess.Exec(t, d, fmt.Sprintf("CREATE TRIGGER indextest_refuse_%d BEFORE %s ON %s BEGIN SELECT RAISE(ABORT, 'refused'); END",
		failures.Add(1), op, table))
}

// IsHashed reports whether the instance at p has a full hash (a file row) and whether it
// records its own sample hash (what a fast hash leaves on an instance that has no file row yet).
func IsHashed(t testing.TB, d *db.DB, p string) (full, sample bool) {
	t.Helper()
	dir, ok, err := lookupDir(dbaccess.SQL(d), path.Dir(p))
	if err != nil || !ok {
		t.Fatalf("IsHashed %s: no such dir (%v)", p, err)
	}
	err = dbaccess.SQL(d).QueryRow("SELECT file_id IS NOT NULL, sha256_sample IS NOT NULL FROM instance WHERE dir_id = ? AND filename = ?",
		dir, path.Base(p)).Scan(&full, &sample)
	if err != nil {
		t.Fatalf("IsHashed %s: %v", p, err)
	}
	return full, sample
}

// dirs creates the dir rows of absolute paths, remembering the ones made.
type dirs struct {
	tx  *sql.Tx
	ids map[string]int64
}

func newDirs(tx *sql.Tx) *dirs { return &dirs{tx: tx, ids: map[string]int64{}} }

func (c *dirs) create(p string) (int64, error) {
	if id, ok := c.ids[p]; ok {
		return id, nil
	}
	var parent any
	var id int64
	for _, part := range db.PathParts(p) {
		err := c.tx.QueryRow("SELECT id FROM dir WHERE parent_id IS ? AND name = ?", parent, part).Scan(&id)
		if err == sql.ErrNoRows {
			var res sql.Result
			if res, err = c.tx.Exec("INSERT INTO dir (parent_id, name, name_lower) VALUES (?, ?, ?)", parent, part, db.Lower(part)); err == nil {
				id, err = res.LastInsertId()
			}
		}
		if err != nil {
			return 0, err
		}
		parent = id
	}
	c.ids[p] = id
	return id, nil
}

// lookupDir finds the id of the dir at absolute path p.
func lookupDir(q interface {
	QueryRow(string, ...any) *sql.Row
}, p string) (id int64, ok bool, err error) {
	var parent any
	for _, part := range db.PathParts(p) {
		err := q.QueryRow("SELECT id FROM dir WHERE parent_id IS ? AND name = ?", parent, part).Scan(&id)
		if err == sql.ErrNoRows {
			return 0, false, nil
		}
		if err != nil {
			return 0, false, err
		}
		parent = id
	}
	return id, parent != nil, nil
}
