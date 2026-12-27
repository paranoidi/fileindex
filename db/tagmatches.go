package db

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"slices"
)

// DirID names a dir in the results of one TagMatches call. It is opaque and comparable, so it
// can key a map; it means nothing to another call, and is not a path (DirNode has the name and
// the parent to build one from).
type DirID struct{ id int64 }

// DirNode is a dir's place in the tree: its own name and its parent, if it has one.
type DirNode struct {
	Parent    DirID
	HasParent bool
	Name      string
}

// TagMatches is what carries a set of tags: the files and dirs that carry them themselves, and
// the dirs above them, which is all a tree view of the matches needs.
type TagMatches struct {
	// Files are the matching files by dir, each list sorted by name. Name, Size, Mtime and
	// Hashed and Sampled are set.
	Files map[DirID][]ListedFile
	// Matched are the dirs that carry the tags themselves.
	Matched map[DirID]bool
	// Dirs holds every dir holding a matching file, every matched dir and all their ancestors.
	Dirs map[DirID]DirNode
}

const (
	tagNames = `SELECT id FROM tag WHERE name IN (SELECT value FROM json_each(?1))`

	// matchedFiles selects the instances carrying at least ?2 of the tags named in ?1, by content
	// (tags on absent content match nothing) or pending.
	matchedFiles = `WITH hit(inst, tag) AS (
  SELECT i.id, ct.tag_id FROM content_tag ct CROSS JOIN file f ON f.sha256 = ct.sha256 CROSS JOIN instance i ON i.file_id = f.id
  WHERE ct.tag_id IN (` + tagNames + `)
  UNION SELECT instance_id, tag_id FROM pending_tag WHERE tag_id IN (` + tagNames + `))
SELECT i.dir_id, i.filename, i.size, i.mtime, i.file_id IS NOT NULL,
i.file_id IS NULL AND i.sha256_sample IS NOT NULL
FROM (SELECT inst FROM hit GROUP BY inst HAVING COUNT(DISTINCT tag) >= ?2) m CROSS JOIN instance i ON i.id = m.inst`

	matchedDirs = `SELECT dir_id FROM dir_tag WHERE tag_id IN (` + tagNames + `) AND dir_id IS NOT NULL
GROUP BY dir_id HAVING COUNT(DISTINCT tag_id) >= ?2`

	// aboveDirs lists the dirs in ?1 (a JSON array of ids) and all their ancestors.
	aboveDirs = `WITH RECURSIVE above(id, parent_id, name) AS (
  SELECT id, parent_id, name FROM dir WHERE id IN (SELECT value FROM json_each(?1))
  UNION SELECT d.id, d.parent_id, d.name FROM dir d JOIN above ON d.id = above.parent_id)
SELECT id, parent_id, name FROM above`
)

// TagMatches finds what carries tags: files by their content's tags (or a pending tag while
// unhashed), dirs by their own, those with all of tags (all) or any of them. It never walks the
// tree. It reads in one transaction, so a prune running meanwhile cannot take a dir from under
// the paths built from the result. An unknown tag matches nothing when all are required.
func (d *DB) TagMatches(ctx context.Context, tags []string, all bool) (TagMatches, error) {
	ms := TagMatches{Files: map[DirID][]ListedFile{}, Matched: map[DirID]bool{}, Dirs: map[DirID]DirNode{}}
	tags = slices.Compact(slices.Sorted(slices.Values(tags)))
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return ms, err
	}
	defer func() { _ = tx.Rollback() }()
	names, err := json.Marshal(tags)
	if err != nil {
		return ms, err
	}
	need := 1
	if all {
		need = len(tags)
	}
	var known int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM tag WHERE name IN (SELECT value FROM json_each(?1))`, string(names)).Scan(&known); err != nil {
		return ms, err
	}
	if known < need { // an unknown tag matches nothing when all are required; none known, nothing at all
		return ms, nil
	}
	seed := map[int64]bool{}
	rows, err := tx.QueryContext(ctx, matchedFiles, string(names), need)
	if err != nil {
		return ms, err
	}
	for rows.Next() {
		var dir int64
		var f ListedFile
		var mtime sql.NullInt64
		if err := rows.Scan(&dir, &f.Name, &f.Size, &mtime, &f.Hashed, &f.Sampled); err != nil {
			_ = rows.Close()
			return ms, err
		}
		f.Mtime = mtimeTime(mtime)
		ms.Files[DirID{dir}] = append(ms.Files[DirID{dir}], f)
		seed[dir] = true
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return ms, err
	}
	rows, err = tx.QueryContext(ctx, matchedDirs, string(names), need)
	if err != nil {
		return ms, err
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return ms, err
		}
		ms.Matched[DirID{id}], seed[id] = true, true
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return ms, err
	}
	if len(seed) == 0 {
		return ms, nil
	}
	ids := make([]int64, 0, len(seed))
	for id := range seed {
		ids = append(ids, id)
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return ms, err
	}
	rows, err = tx.QueryContext(ctx, aboveDirs, string(list))
	if err != nil {
		return ms, err
	}
	for rows.Next() {
		var id int64
		var up *int64
		var n DirNode
		if err := rows.Scan(&id, &up, &n.Name); err != nil {
			_ = rows.Close()
			return ms, err
		}
		if up != nil { // the root rows have none
			n.Parent, n.HasParent = DirID{*up}, true
		}
		ms.Dirs[DirID{id}] = n
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return ms, err
	}
	for _, list := range ms.Files {
		slices.SortFunc(list, func(a, b ListedFile) int { return cmp.Compare(a.Name, b.Name) })
	}
	return ms, ctx.Err()
}
