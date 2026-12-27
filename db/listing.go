package db

import (
	"database/sql"
	"time"
)

// Per-directory listings for callers that show a column of facts about the entries of one dir
// (copies, hash, first and last seen, indexed files below). Each takes the dir's path and
// answers by entry name; a path the index lacks answers empty (IsDir tells it from an empty
// dir). Name keys of the file and the subdir maps never clash in one query: a file and a subdir
// of the same name share a key only where noted.

// copiesQuery counts, per file directly in a dir, the indexed files with the same content: the
// same metadata-free hash for a JPEG (as Duplicates groups them), else the same file row.
// An empty file gives 0, hashed or not: all empty files share one content, so the count says
// nothing. Other unhashed files have no row.
const copiesQuery = `SELECT i.filename, CASE WHEN i.size = 0 THEN 0
WHEN f.sha256_noexif_jpeg IS NOT NULL
THEN (SELECT COUNT(*) FROM instance i2 JOIN file f2 ON f2.id = i2.file_id WHERE f2.sha256_noexif_jpeg = f.sha256_noexif_jpeg)
ELSE (SELECT COUNT(*) FROM instance i2 WHERE i2.file_id = i.file_id) END
FROM instance i LEFT JOIN file f ON f.id = i.file_id
WHERE i.dir_id IS ? AND (i.file_id IS NOT NULL OR i.size = 0)`

// contentKeyQuery lists, per non-empty file directly in a dir, its content identity: the same
// one copiesQuery counts by (the metadata-free hash for a JPEG, else the sha256). Rows with the
// same value hold the same content. Empty files and unhashed files have no row.
const contentKeyQuery = `SELECT i.filename, COALESCE(f.sha256_noexif_jpeg, f.sha256)
FROM instance i JOIN file f ON f.id = i.file_id
WHERE i.dir_id IS ? AND i.size > 0`

// hashQuery lists the SHA-256 of each file directly in a dir.
const hashQuery = `SELECT i.filename, f.sha256 FROM instance i JOIN file f ON f.id = i.file_id
WHERE i.dir_id IS ?`

// treeFilesQuery counts the indexed files under each subdirectory directly in a dir.
const treeFilesQuery = `WITH RECURSIVE t(top, id) AS (
  SELECT id, id FROM dir WHERE parent_id IS ?
  UNION ALL SELECT t.top, d.id FROM dir d JOIN t ON d.parent_id = t.id)
SELECT top.name, COUNT(i.id) FROM t JOIN dir top ON top.id = t.top
LEFT JOIN instance i ON i.dir_id = t.id GROUP BY t.top`

// seenQuery lists (entry name, created_at, last_seen) for the files and subdirectories directly
// in a dir. The timestamps are read as text (see the package comment).
const seenQuery = `SELECT filename, CAST(created_at AS TEXT), CAST(last_seen AS TEXT) FROM instance WHERE dir_id IS ?
UNION ALL SELECT name, CAST(created_at AS TEXT), CAST(last_seen AS TEXT) FROM dir WHERE parent_id IS ?`

// subtreeQuery totals the indexed files and bytes under a dir and its descendants; a NULL dir
// id is the index root (every top-level dir).
const subtreeQuery = `WITH RECURSIVE t(id) AS (
  SELECT id FROM dir WHERE id IS ?1 OR (?1 IS NULL AND parent_id IS NULL)
  UNION ALL SELECT d.id FROM dir d JOIN t ON d.parent_id = t.id)
SELECT COUNT(i.id), COALESCE(SUM(i.size), 0) FROM t
LEFT JOIN instance i ON i.dir_id = t.id`

// byName runs query, which takes the dir id for each of its parameters and returns (entry name,
// value) rows, as a map by name. A path the index lacks gives nil.
func byName[T any](d *DB, path, query string) (map[string]T, error) {
	id, found, err := d.dirID(path)
	if err != nil || !found {
		return nil, err
	}
	return byNameID[T](d, id, query)
}

func byNameID[T any](d *DB, id int64, query string) (map[string]T, error) {
	args := make([]any, countParams(query))
	for i := range args {
		args[i] = id
	}
	rows, err := d.sql.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]T{}
	for rows.Next() {
		var name string
		var v T
		if err := rows.Scan(&name, &v); err != nil {
			return nil, err
		}
		out[name] = v
	}
	return out, rows.Err()
}

// countParams is how many "?" placeholders query holds (each bound to the dir id).
func countParams(query string) int {
	n := 0
	for i := 0; i < len(query); i++ {
		if query[i] == '?' {
			n++
		}
	}
	return n
}

// CopyCounts counts, per file directly in the dir at path, the indexed files with the same
// content: the same metadata-free hash for a JPEG (as Duplicates groups them), else the same
// file row. An empty file counts 0, hashed or not: all empty files share one content, so the
// count says nothing. Other unhashed files are left out.
func (d *DB) CopyCounts(path string) (map[string]int, error) {
	return byName[int](d, path, copiesQuery)
}

// ContentKeys maps each non-empty hashed file directly in the dir at path to its content
// identity, the one CopyCounts counts by (the metadata-free hash for a JPEG, else the sha256):
// files with the same key hold the same content. Empty and unhashed files are left out.
func (d *DB) ContentKeys(path string) (map[string]string, error) {
	return byName[string](d, path, contentKeyQuery)
}

// FileHashes maps each hashed file directly in the dir at path to its SHA-256.
func (d *DB) FileHashes(path string) (map[string]string, error) {
	return byName[string](d, path, hashQuery)
}

// SubdirFileCounts counts the indexed files under each subdirectory directly in the dir at path.
func (d *DB) SubdirFileCounts(path string) (map[string]int64, error) {
	return byName[int64](d, path, treeFilesQuery)
}

// Subdirs lists the subdirectories directly in the dir at path by name: Name, Unhashed (a
// file below waits to be hashed) and NoHash (one of those has no sample either), from the
// dir's counts, without tags.
func (d *DB) Subdirs(path string) (map[string]ListedDir, error) {
	id, found, err := d.dirID(path)
	if err != nil || !found {
		return nil, err
	}
	rows, err := d.sql.Query("SELECT name, unhashed_below > 0, unhashed_below > sampled_below FROM dir WHERE parent_id IS ?", id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]ListedDir{}
	for rows.Next() {
		var s ListedDir
		if err := rows.Scan(&s.Name, &s.Unhashed, &s.NoHash); err != nil {
			return nil, err
		}
		out[s.Name] = s
	}
	return out, rows.Err()
}

// Seen is when an entry was first and last seen by a scan, in UTC; a zero time is unknown.
type Seen struct{ First, Last time.Time }

// EntrySeen maps the files and subdirectories directly in the dir at path to when they were
// first and last seen. A file and a subdir of one name share a key, the subdir winning.
func (d *DB) EntrySeen(path string) (map[string]Seen, error) {
	id, found, err := d.dirID(path)
	if err != nil || !found {
		return nil, err
	}
	rows, err := d.sql.Query(seenQuery, id, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]Seen{}
	for rows.Next() {
		var name string
		var first, last sql.NullString
		if err := rows.Scan(&name, &first, &last); err != nil {
			return nil, err
		}
		out[name] = Seen{First: parseStamp(first.String), Last: parseStamp(last.String)}
	}
	return out, rows.Err()
}

// parseStamp reads a stored CURRENT_TIMESTAMP ("YYYY-MM-DD HH:MM:SS", UTC), also with
// fractional seconds or as RFC 3339 (imported rows); the zero time when it is none of those.
func parseStamp(s string) time.Time {
	for _, layout := range []string{time.DateTime, "2006-01-02 15:04:05.999999999", time.RFC3339Nano} {
		if t, err := time.ParseInLocation(layout, s, time.UTC); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// SubtreeTotals counts the indexed files and their bytes in the dir at path and all below it.
// "/" is the whole index (every top-level dir); a path the index lacks totals zero.
func (d *DB) SubtreeTotals(path string) (files, bytes int64, err error) {
	if path == "/" {
		return d.subtreeTotals(nil)
	}
	id, found, err := d.dirID(path)
	if err != nil || !found {
		return 0, 0, err
	}
	return d.subtreeTotals(id)
}

// SubtreeTotalsOf is SubtreeTotals for a dir a TagMatches result named, skipping the path lookup. A dir removed since totals zero.
func (d *DB) SubtreeTotalsOf(id DirID) (files, bytes int64, err error) {
	return d.subtreeTotals(id.id)
}

func (d *DB) subtreeTotals(id any) (files, bytes int64, err error) {
	err = d.sql.QueryRow(subtreeQuery, id).Scan(&files, &bytes)
	return files, bytes, err
}
