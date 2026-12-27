package db

import (
	"database/sql"
	"strings"
	"time"
)

// ExportHeader is the CSV header; one row per instance, file columns repeated.
var ExportHeader = []string{"md5", "sha256", "sha256_noexif_jpeg", "sha256_sample", "filesize",
	"file_created_at", "file_last_seen", "path", "filename", "mtime", "instance_created_at", "instance_last_seen"}

// ExportRows calls fn with every instance as a row in ExportHeader order, sorted
// by md5, dir id, filename. Unhashed instances have no md5 and are left out. NULL is "". mtime is RFC 3339 with nanoseconds in UTC; the other timestamps are the stored text.
func (d *DB) ExportRows(fn func([]string) error) error {
	rows, err := d.sql.Query(`SELECT f.md5, f.sha256, f.sha256_noexif_jpeg, f.sha256_sample, f.filesize,
CAST(f.created_at AS TEXT), CAST(f.last_seen AS TEXT), i.dir_id, i.filename, i.mtime,
CAST(i.created_at AS TEXT), CAST(i.last_seen AS TEXT)
FROM file f JOIN instance i ON f.id = i.file_id
ORDER BY f.md5, i.dir_id, i.filename`)
	if err != nil {
		return err
	}
	defer rows.Close()
	paths := dirPaths{}
	if err := paths.loadAll(d.sql); err != nil { // an export touches nearly every dir
		return err
	}
	for rows.Next() {
		var v [12]sql.NullString
		var dir int64
		var mtime sql.NullInt64
		if err := rows.Scan(&v[0], &v[1], &v[2], &v[3], &v[4], &v[5], &v[6], &dir, &v[8], &mtime, &v[10], &v[11]); err != nil {
			return err
		}
		if mtime.Valid {
			v[9] = sql.NullString{String: time.Unix(0, mtime.Int64).UTC().Format(time.RFC3339Nano), Valid: true}
		}
		p, err := paths.dir(d.sql, dir)
		if err != nil {
			return err
		}
		v[7] = sql.NullString{String: p, Valid: true}
		rec := make([]string, len(v))
		for i, s := range v {
			rec[i] = s.String
		}
		if err := fn(rec); err != nil {
			return err
		}
	}
	return rows.Err()
}

// ImportRow is one validated CSV row; "" means empty. Mtime is the zero time when empty.
type ImportRow struct {
	MD5, SHA256, NoExifJPEG, Sample string
	Size                            int64
	FileCreated, FileLastSeen       string
	Path, Filename                  string
	Mtime                           time.Time
	InstCreated, InstLastSeen       string
}

// mtimeArg is the stored form of t: Unix nanoseconds, NULL for the zero time.
func mtimeArg(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return MtimeNanos(t)
}

// nullIfEmpty maps "" to NULL for nullable columns.
func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// insertOmittingEmpty inserts cols, leaving out timestamp columns whose value
// is "" so their DEFAULT applies.
func insertOmittingEmpty(tx *sql.Tx, table string, cols []string, vals []any, timestamps map[string]string) (sql.Result, error) {
	for c, v := range timestamps {
		if v != "" {
			cols = append(cols, c)
			vals = append(vals, v)
		}
	}
	q := "INSERT INTO " + table + " (" + strings.Join(cols, ", ") + ") VALUES (" +
		strings.TrimSuffix(strings.Repeat("?, ", len(cols)), ", ") + ")"
	return tx.Exec(q, vals...)
}

// ImportBatch records rows in one transaction. Files are matched by md5; within
// a batch the first row for an md5 supplies its file columns. An instance is
// matched by dir + filename and pointed at the row's file.
// Returns new file rows and new instances.
func (d *DB) ImportBatch(rows []ImportRow) (files, instances int, err error) {
	tx, err := d.begin()
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	fileIDs := map[string]int64{}
	deltas := unhashedDeltas{} // instances that gained a file
	for _, r := range rows {
		fileID, seen := fileIDs[r.MD5]
		if !seen {
			err := tx.QueryRow("SELECT id FROM file WHERE md5 = ?", r.MD5).Scan(&fileID)
			switch {
			case err == sql.ErrNoRows:
				res, err := insertOmittingEmpty(tx, "file",
					[]string{"md5", "sha256", "sha256_noexif_jpeg", "sha256_sample", "filesize"},
					[]any{r.MD5, r.SHA256, nullIfEmpty(r.NoExifJPEG), nullIfEmpty(r.Sample), r.Size},
					map[string]string{"created_at": r.FileCreated, "last_seen": r.FileLastSeen})
				if err != nil {
					return 0, 0, err
				}
				fileID, _ = res.LastInsertId()
				files++
			case err != nil:
				return 0, 0, err
			case r.FileLastSeen != "":
				if _, err := tx.Exec("UPDATE file SET last_seen = ? WHERE id = ?", r.FileLastSeen, fileID); err != nil {
					return 0, 0, err
				}
			}
			fileIDs[r.MD5] = fileID
		}

		dirID, err := getOrCreatePath(tx, r.Path)
		if err != nil {
			return 0, 0, err
		}
		var instID int64
		var unhashed, sampled int64
		err = tx.QueryRow("SELECT id, file_id IS NULL, file_id IS NULL AND sha256_sample IS NOT NULL FROM instance WHERE dir_id = ? AND filename = ?",
			dirID, r.Filename).Scan(&instID, &unhashed, &sampled)
		switch err {
		case sql.ErrNoRows:
			_, err = insertOmittingEmpty(tx, "instance",
				[]string{"file_id", "dir_id", "filename", "filename_lower", "size", "mtime"},
				[]any{fileID, dirID, r.Filename, Lower(r.Filename), r.Size, mtimeArg(r.Mtime)},
				map[string]string{"created_at": r.InstCreated, "last_seen": r.InstLastSeen})
			instances++
		case nil:
			deltas.add(dirID, -unhashed, -sampled)
			_, err = tx.Exec("UPDATE instance SET file_id = ?, size = ?, mtime = ?, last_seen = COALESCE(?, last_seen) WHERE id = ?",
				fileID, r.Size, mtimeArg(r.Mtime), nullIfEmpty(r.InstLastSeen), instID)
		}
		if err != nil {
			return 0, 0, err
		}
	}
	if err := bumpUnhashed(tx, deltas); err != nil {
		return 0, 0, err
	}
	return files, instances, tx.Commit()
}
