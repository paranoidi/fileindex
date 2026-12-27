package db

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"slices"
	"time"
)

// Entry is one instance under a dir, for diff and filesystem checks.
type Entry struct {
	Path    string // full path
	Content string // sha256_noexif_jpeg if set, else sha256
	SHA256  string
	MD5     string
	IsJPEG  bool // has a sha256_noexif_jpeg
	Hashed  bool // false while the instance waits to be hashed; the hash fields are then empty
	Sampled bool // waiting, with its sample hashed
	Size    int64
	Mtime   time.Time // zero when NULL; Entry.Recorded compares it with a file
}

// Recorded is the entry's size and mtime for comparing with a file.
func (e Entry) Recorded() Recorded {
	r := recordedAt(e.Size, e.Mtime)
	r.Hashed, r.Sampled = e.Hashed, e.Sampled
	return r
}

// FilesUnder lists the instances directly in the dir at path, or in its whole
// tree with recursive, sorted by path. A path the index lacks lists nothing.
func (d *DB) FilesUnder(path string, recursive bool) ([]Entry, error) {
	id, found, err := d.dirID(path)
	if err != nil || !found {
		return nil, err
	}
	return d.filesUnder(id, recursive)
}

func (d *DB) filesUnder(id int64, recursive bool) ([]Entry, error) {
	q := `SELECT i.dir_id, i.filename, COALESCE(f.sha256_noexif_jpeg, f.sha256, ''), COALESCE(f.sha256, ''), COALESCE(f.md5, ''),
COALESCE(f.sha256_noexif_jpeg IS NOT NULL, 0), i.size, i.mtime, i.file_id IS NOT NULL,
i.file_id IS NULL AND i.sha256_sample IS NOT NULL
FROM instance i LEFT JOIN file f ON i.file_id = f.id `
	if recursive {
		q = treeCTE + q + "WHERE i.dir_id IN (SELECT id FROM dir_tree)"
	} else {
		q += "WHERE i.dir_id = ?"
	}
	rows, err := d.sql.Query(q, id)
	if err != nil {
		return nil, err
	}
	var out []Entry
	var dirs []int64
	for rows.Next() {
		var e Entry
		var dir int64
		var mtime sql.NullInt64
		if err := rows.Scan(&dir, &e.Path, &e.Content, &e.SHA256, &e.MD5, &e.IsJPEG, &e.Size, &mtime, &e.Hashed, &e.Sampled); err != nil {
			rows.Close()
			return nil, err
		}
		e.Mtime = mtimeTime(mtime)
		out = append(out, e)
		dirs = append(dirs, dir)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	paths := dirPaths{}
	if err := paths.preload(d.sql, dirs); err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].Path, err = paths.file(d.sql, dirs[i], out[i].Path); err != nil {
			return nil, err
		}
	}
	slices.SortFunc(out, func(a, b Entry) int { return cmp.Compare(a.Path, b.Path) })
	return out, nil
}

// DupGroup is a set of instances with the same content (metadata-free hash for
// JPEGs, else sha256).
type DupGroup struct {
	Size      int64 // smallest instance size
	Wasted    int64 // total size minus the largest copy
	Locations []string
	// Unverified are the Locations that are only fast-hashed (PotentialDuplicates).
	Unverified []string
}

// scopeFilter resolves scope, the dir paths a query is limited to, to the ids of
// their trees. nil, or a scope holding "/", is the whole index: a nil filter. Paths the
// index lacks add nothing, so a non-nil scope of only those gives an empty non-nil filter,
// which matches nothing.
func (d *DB) scopeFilter(scope []string) ([]int64, error) {
	if scope == nil || slices.Contains(scope, "/") {
		return nil, nil
	}
	filter := []int64{}
	for _, p := range scope {
		id, found, err := d.dirID(p)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		ids, err := treeIDs(d.sql, &id, true)
		if err != nil {
			return nil, err
		}
		filter = append(filter, ids...)
	}
	return filter, nil
}

// Duplicates ignores unhashed instances. It returns content groups with 2+ instances, biggest first. With a
// scope (dir paths), a group is kept if any instance is inside the trees of the scope's dirs, or
// with within, only if all are. Instances are read as rows, so names with
// "; " are safe.
//
// A nil scope, or one holding "/", is the whole index. A non-nil scope reads its trees: the query starts from the
// content keys of the scope's dirs and looks the other copies up through the
// file hash indexes, so its cost follows the scope, not the index; a group
// inside the scope always has a key there. Paths the index lacks add nothing: a
// non-nil scope of only those has no groups.
func (d *DB) Duplicates(scope []string, within bool) ([]DupGroup, error) {
	filter, err := d.scopeFilter(scope)
	if err != nil {
		return nil, err
	}
	return d.duplicates(filter, within)
}

// PotentialDuplicates is Duplicates for the sets of 2+ instances with the same
// size and sample hash where at least one is only fast-hashed; see potentialDuplicates.
func (d *DB) PotentialDuplicates(scope []string, within bool) ([]DupGroup, error) {
	filter, err := d.scopeFilter(scope)
	if err != nil {
		return nil, err
	}
	return d.potentialDuplicates(filter, within)
}

// CountNotFullyHashed counts the instances of at least minSize without a full
// hash inside scope's trees (nil = everywhere, as in Duplicates): fast-hashed
// ones, and those with no hash at all.
func (d *DB) CountNotFullyHashed(scope []string, minSize int64) (fast, none int, err error) {
	filter, err := d.scopeFilter(scope)
	if err != nil {
		return 0, 0, err
	}
	return d.countNotFullyHashed(filter, minSize)
}

// duplicates is Duplicates over a filter of dir ids: nil is the whole index, an
// empty non-nil filter has none.
func (d *DB) duplicates(filter []int64, within bool) ([]DupGroup, error) {
	if filter != nil {
		ids, err := json.Marshal(filter)
		if err != nil {
			return nil, err
		}
		// A key's members are the Files sharing its no-EXIF hash, plus the non-JPEG Files
		// whose sha256 is the key (a stripped JPEG stored under a non-JPEG name). CROSS JOIN
		// fixes the order so each lookup uses idx_file_sha256_noexif_jpeg or idx_file_sha256.
		return d.dupGroups(`WITH keys(k) AS (
    SELECT DISTINCT COALESCE(f.sha256_noexif_jpeg, f.sha256)
    FROM instance i CROSS JOIN file f ON f.id = i.file_id
    WHERE i.dir_id IN (SELECT value FROM json_each(?)) AND f.filesize > 0
), members(id, k) AS (
    SELECT f.id, keys.k FROM keys CROSS JOIN file f ON f.sha256_noexif_jpeg = keys.k
    UNION
    SELECT f.id, keys.k FROM keys CROSS JOIN file f ON f.sha256 = keys.k WHERE f.sha256_noexif_jpeg IS NULL
)
SELECT m.k, f.filesize, i.dir_id, i.filename, 0
FROM members m CROSS JOIN file f ON f.id = m.id CROSS JOIN instance i ON i.file_id = f.id`, filter, within, string(ids))
	}
	// Finds the file rows in a group from indexes alone, then reads only those: a File
	// with 2+ instances, Files sharing a no-EXIF hash, and a File whose sha256 is another
	// one's no-EXIF hash (a stripped JPEG stored under a non-JPEG name). Grouping every
	// file by the COALESCE key instead took about 3x as long on 10M files. A file row with no
	// instance can leave a group with one location, which dupGroups drops.
	return d.dupGroups(`WITH cand(id) AS (
    SELECT file_id FROM instance WHERE file_id IS NOT NULL GROUP BY file_id HAVING COUNT(*) > 1
    UNION
    SELECT id FROM file WHERE sha256_noexif_jpeg IN (
        SELECT sha256_noexif_jpeg FROM file WHERE sha256_noexif_jpeg IS NOT NULL
        GROUP BY sha256_noexif_jpeg HAVING COUNT(*) > 1)
    UNION
    SELECT a.id FROM file a CROSS JOIN file b ON b.sha256 = a.sha256_noexif_jpeg WHERE b.sha256_noexif_jpeg IS NULL
    UNION
    SELECT b.id FROM file a CROSS JOIN file b ON b.sha256 = a.sha256_noexif_jpeg WHERE b.sha256_noexif_jpeg IS NULL
)
SELECT COALESCE(f.sha256_noexif_jpeg, f.sha256), f.filesize, i.dir_id, i.filename, 0
FROM cand c CROSS JOIN file f ON f.id = c.id CROSS JOIN instance i ON i.file_id = f.id
WHERE f.filesize > 0`, filter, within)
}

// potentialDuplicates returns the sets of 2+ instances with the same size and
// sample hash where at least one is only fast-hashed, biggest first; filter and
// within work as in Duplicates. A set with no fast-hashed member is left out:
// its full hashes already say whether it is a duplicate.
func (d *DB) potentialDuplicates(filter []int64, within bool) ([]DupGroup, error) {
	// Starts from the fast-hashed rows and looks hashed ones up by their keys (CROSS
	// JOIN fixes that order), so its cost follows the number of fast-hashed files, not
	// the size of the index. INDEXED BY because the planner otherwise picks
	// idx_instance_file_id and reads every unhashed row, 700x slower on 500k of them.
	return d.dupGroups(`WITH fast AS (
    SELECT size, sha256_sample AS head, dir_id, filename
    FROM instance INDEXED BY idx_instance_fast WHERE file_id IS NULL AND sha256_sample IS NOT NULL
), inst AS (
    SELECT size, head, dir_id, filename, 1 AS fast FROM fast
    UNION ALL
    SELECT i.size, k.head, i.dir_id, i.filename, 0
    FROM (SELECT DISTINCT size, head FROM fast) k
    CROSS JOIN file f ON f.sha256_sample = k.head
    CROSS JOIN instance i ON i.file_id = f.id AND i.size = k.size
)
SELECT size || ':' || head, size, dir_id, filename, fast
FROM (SELECT *, COUNT(*) OVER (PARTITION BY size, head) AS n FROM inst)
WHERE n > 1`, filter, within)
}

// countNotFullyHashed is CountNotFullyHashed over a filter of dir ids.
func (d *DB) countNotFullyHashed(filter []int64, minSize int64) (fast, none int, err error) {
	q, args := "SELECT COUNT(*), COUNT(sha256_sample) FROM instance WHERE file_id IS NULL AND size >= ?", []any{minSize}
	if filter != nil {
		ids, err := json.Marshal(filter)
		if err != nil {
			return 0, 0, err
		}
		q, args = q+" AND dir_id IN (SELECT value FROM json_each(?))", append(args, string(ids))
	}
	var total int
	err = d.sql.QueryRow(q, args...).Scan(&total, &fast)
	return fast, total - fast, err
}

// dupGroups groups query's rows (key, size, dir_id, filename, fast) by key,
// drops groups with under 2 instances, applies filter and within, and sorts the
// groups biggest first. args are the query's arguments. Dir paths are resolved
// only for the groups kept.
func (d *DB) dupGroups(query string, filter []int64, within bool, args ...any) ([]DupGroup, error) {
	rows, err := d.sql.Query(query, args...)
	if err != nil {
		return nil, err
	}
	type inst struct {
		size int64
		dir  int64
		name string
		fast bool
	}
	byHash := map[string][]inst{}
	var order []string
	for rows.Next() {
		var h string
		var in inst
		if err := rows.Scan(&h, &in.size, &in.dir, &in.name, &in.fast); err != nil {
			rows.Close()
			return nil, err
		}
		if _, ok := byHash[h]; !ok {
			order = append(order, h)
		}
		byHash[h] = append(byHash[h], in)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	inFilter := map[int64]bool{}
	for _, id := range filter {
		inFilter[id] = true
	}
	var kept []string
	var dirs []int64
	for _, h := range order {
		insts := byHash[h]
		if len(insts) < 2 {
			continue
		}
		if filter != nil {
			n := 0
			for _, in := range insts {
				if inFilter[in.dir] {
					n++
				}
			}
			if n == 0 || (within && n < len(insts)) {
				continue
			}
		}
		kept = append(kept, h)
		for _, in := range insts {
			dirs = append(dirs, in.dir)
		}
	}
	if len(kept) == 0 {
		return nil, nil
	}
	paths := dirPaths{}
	if err := paths.preload(d.sql, dirs); err != nil {
		return nil, err
	}
	type keyed struct {
		hash string
		g    DupGroup
	}
	var groups []keyed
	for _, h := range kept {
		insts := byHash[h]
		g := DupGroup{Size: insts[0].size}
		var total, largest int64
		for _, in := range insts {
			g.Size = min(g.Size, in.size)
			largest = max(largest, in.size)
			total += in.size
			p, err := paths.file(d.sql, in.dir, in.name)
			if err != nil {
				return nil, err
			}
			g.Locations = append(g.Locations, p)
			if in.fast {
				g.Unverified = append(g.Unverified, p)
			}
		}
		g.Wasted = total - largest
		slices.Sort(g.Locations)
		groups = append(groups, keyed{h, g})
	}
	slices.SortFunc(groups, func(a, b keyed) int {
		return cmp.Or(cmp.Compare(b.g.Size, a.g.Size), cmp.Compare(a.hash, b.hash))
	})
	out := make([]DupGroup, len(groups))
	for i, k := range groups {
		out[i] = k.g
	}
	return out, nil
}

// FileRecord is what the index holds for one instance.
type FileRecord struct {
	MD5, SHA256 string // empty while Hashed is false
	Hashed      bool
	Sampled     bool      // waiting, with its sample hashed
	Mtime       time.Time // zero if unset
	Size        int64
}

// Recorded is the record's size and mtime for comparing with a file.
func (r FileRecord) Recorded() Recorded {
	rec := recordedAt(r.Size, r.Mtime)
	rec.Hashed, rec.Sampled = r.Hashed, r.Sampled
	return rec
}

// FileInfo looks up the instance at an absolute file path.
func (d *DB) FileInfo(path string) (FileRecord, bool, error) {
	var r FileRecord
	var mtime sql.NullInt64
	dirID, found, err := dirByPath(d.sql, filepath.Dir(path))
	if err != nil || !found {
		return r, false, err
	}
	err = d.sql.QueryRow(`SELECT COALESCE(f.md5, ''), COALESCE(f.sha256, ''), i.file_id IS NOT NULL,
i.file_id IS NULL AND i.sha256_sample IS NOT NULL, i.size, i.mtime
FROM instance i LEFT JOIN file f ON i.file_id = f.id
WHERE i.dir_id = ? AND i.filename = ?`, *dirID, filepath.Base(path)).Scan(&r.MD5, &r.SHA256, &r.Hashed, &r.Sampled, &r.Size, &mtime)
	r.Mtime = mtimeTime(mtime)
	if err == sql.ErrNoRows {
		return r, false, nil
	}
	return r, err == nil, err
}

// DirTags returns the tag names of the dir at path, sorted; a path the index
// lacks has none.
func (d *DB) DirTags(path string) ([]string, error) {
	id, found, err := d.dirID(path)
	if err != nil || !found {
		return nil, err
	}
	return d.strings(`SELECT t.name FROM tag t JOIN dir_tag dt ON t.id = dt.tag_id
WHERE dt.dir_id = ? ORDER BY t.name`, id)
}
