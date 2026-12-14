// Package dbtest seeds index rows directly, so command tests don't need a real scan.
package dbtest

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"path"
	"path/filepath"
	"testing"
	"time"

	"github.com/paranoidi/fileindex/db"
)

// New returns an initialised DB in a temp dir.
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

// Exec runs fixture statements in one write transaction. Schema changes must go
// through the write pool: its connections would otherwise parse DDL (an ALTER
// TABLE in a migration) against the schema they cached before the fixture.
func Exec(t testing.TB, d *db.DB, qs ...string) {
	t.Helper()
	tx, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, q := range qs {
		if _, err := tx.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// MtimeV14 turns a current schema back into v14: instance.mtime is a TIMESTAMP
// column again, empty (a fixture sets text values). Start of a v14 migration fixture.
const MtimeV14 = `ALTER TABLE instance ADD COLUMN mtime_text TIMESTAMP;
ALTER TABLE instance DROP COLUMN mtime;
ALTER TABLE instance RENAME COLUMN mtime_text TO mtime;
DELETE FROM schema_version;
INSERT INTO schema_version (version) VALUES (14);
`

// UnhashedV13 turns a current schema back into v13: no unhashed counts on dirs.
// Start of a v13 migration fixture.
const UnhashedV13 = `ALTER TABLE dir DROP COLUMN unhashed_below;
DELETE FROM schema_version;
INSERT INTO schema_version (version) VALUES (13);
`

// PrintV12 turns a current schema back into v12 (UnhashedV13, then no directory
// prints). Start of a v12 migration fixture.
const PrintV12 = UnhashedV13 + `DROP TABLE dir_print_entry;
DROP TABLE dir_print_tag;
DROP TABLE dir_print;
DELETE FROM schema_version;
INSERT INTO schema_version (version) VALUES (12);
`

// SampleV11 turns a current schema back into v11 (PrintV12, then no sample tags,
// and the sample hash columns under their first-8-KB name). Start of a v11
// migration fixture.
const SampleV11 = PrintV12 + `DROP TABLE sample_tag;
DROP INDEX idx_file_sha256_sample;
ALTER TABLE file RENAME COLUMN sha256_sample TO sha256_8kb;
ALTER TABLE instance RENAME COLUMN sha256_sample TO sha256_8kb;
CREATE INDEX idx_file_sha256_8kb ON file(sha256_8kb);
DELETE FROM schema_version;
INSERT INTO schema_version (version) VALUES (11);
`

// FileTagsV10 turns a current schema back into v11 (SampleV11) and its file tags
// into v10's file_tag, as the start of building a fixture for a migration.
const FileTagsV10 = SampleV11 + `DROP TABLE content_tag;
DROP TABLE pending_tag;
CREATE TABLE file_tag (
    tag_id INTEGER NOT NULL,
    instance_id INTEGER NOT NULL,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (tag_id) REFERENCES tag(id) ON DELETE CASCADE,
    FOREIGN KEY (instance_id) REFERENCES instance(id) ON DELETE CASCADE,
    UNIQUE(tag_id, instance_id)
);
CREATE INDEX idx_file_tag_instance_id ON file_tag(instance_id);`

// Mtime is the mtime AddFile stores; MtimeText is how the CLI shows it in the
// local zone.
var Mtime = time.Date(2024, 1, 2, 3, 4, 5, 0, time.Local)

const MtimeText = "2024-01-02 03:04:05"

// AddFile records content as an instance at the absolute path p, creating the dirs
// and the file row (md5, sha256, sha256_sample of content; no noexif hash) as needed.
// Returns the instance id.
func AddFile(t testing.TB, d *db.DB, p, content string) int64 {
	t.Helper()
	m := md5.Sum([]byte(content))
	s := sha256.Sum256([]byte(content))
	head := content[:min(len(content), 8192)]
	s8 := sha256.Sum256([]byte(head))

	dirID, err := db.GetOrCreatePath(d, path.Dir(p))
	if err != nil {
		t.Fatal(err)
	}
	var fileID int64
	err = d.QueryRow("SELECT id FROM file WHERE sha256 = ?", hex.EncodeToString(s[:])).Scan(&fileID)
	if err != nil {
		res, err := d.Exec("INSERT INTO file (md5, sha256, sha256_sample, filesize) VALUES (?, ?, ?, ?)",
			hex.EncodeToString(m[:]), hex.EncodeToString(s[:]), hex.EncodeToString(s8[:]), len(content))
		if err != nil {
			t.Fatal(err)
		}
		fileID, _ = res.LastInsertId()
	}
	name := path.Base(p)
	res, err := d.Exec("INSERT INTO instance (file_id, dir_id, filename, filename_lower, size, mtime) VALUES (?, ?, ?, ?, ?, ?)",
		fileID, dirID, name, db.Lower(name), len(content), db.MtimeNanos(Mtime))
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}
