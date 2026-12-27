package db

import (
	"encoding/json"
)

// dir.unhashed_below is the number of instances with no file (file_id IS NULL)
// in the dir's subtree, the dir's own included, and dir.sampled_below the number
// of those that have a sample (fast-hashed). Every writer that adds, removes,
// moves, hashes, samples or unhashes an instance, or moves or deletes a dir,
// adjusts them in its own transaction (bumpUnhashed), so a dir's scanning state
// reads from one row. They are kept in Go and not by triggers: a trigger cannot
// use WITH, and would fire once per level per row (docs/adr/0004).

// hashCounts is a change to a dir's two counts; sampled instances are in both.
type hashCounts struct{ unhashed, sampled int64 }

// unhashedDeltas is the change to the counts, by the dir that holds the
// instances. The dir's ancestors follow in bumpUnhashed.
type unhashedDeltas map[int64]hashCounts

// add records unhashed instances, sampled of them, gained (or lost, when
// negative) by dir. A nil dir is the virtual root, which holds none.
func (m unhashedDeltas) add(dir *int64, unhashed, sampled int64) {
	if dir != nil {
		c := m[*dir]
		m[*dir] = hashCounts{c.unhashed + unhashed, c.sampled + sampled}
	}
}

// bumpUnhashed adds each delta to its dir and to every ancestor, in one
// statement. Seeds that share ancestors sum there. Zero sums are not written.
func bumpUnhashed(q querier, deltas unhashedDeltas) error {
	rows := make([][3]int64, 0, len(deltas))
	for id, c := range deltas {
		if c != (hashCounts{}) {
			rows = append(rows, [3]int64{id, c.unhashed, c.sampled})
		}
	}
	if len(rows) == 0 {
		return nil
	}
	list, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	_, err = q.Exec(`WITH RECURSIVE up(id, n, s) AS (
    SELECT value->>0, value->>1, value->>2 FROM json_each(?)
    UNION ALL
    SELECT d.parent_id, up.n, up.s FROM up JOIN dir d ON d.id = up.id WHERE d.parent_id IS NOT NULL
)
UPDATE dir SET unhashed_below = unhashed_below + t.n, sampled_below = sampled_below + t.s
FROM (SELECT id, SUM(n) AS n, SUM(s) AS s FROM up GROUP BY id HAVING SUM(n) <> 0 OR SUM(s) <> 0) t WHERE dir.id = t.id`, string(list))
	return err
}

// Recount rebuilds every dir's unhashed and sampled counts from the instances: a
// repair for a database whose counts were damaged, and what the schema migration
// runs.
func (d *DB) Recount() error {
	tx, err := d.begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := recount(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// recount zeroes the counters, then walks up from each dir holding unhashed
// instances.
// ponytail: costs unhashed dirs x depth; a top-down pass over the tree would
// not, if that ever shows.
func recount(q querier) error {
	if _, err := q.Exec("UPDATE dir SET unhashed_below = 0, sampled_below = 0 WHERE unhashed_below <> 0 OR sampled_below <> 0"); err != nil {
		return err
	}
	_, err := q.Exec(`WITH RECURSIVE up(id, n, s) AS (
    SELECT dir_id, COUNT(*), COUNT(sha256_sample) FROM instance WHERE file_id IS NULL GROUP BY dir_id
    UNION ALL
    SELECT d.parent_id, up.n, up.s FROM up JOIN dir d ON d.id = up.id WHERE d.parent_id IS NOT NULL
)
UPDATE dir SET unhashed_below = t.n, sampled_below = t.s
FROM (SELECT id, SUM(n) AS n, SUM(s) AS s FROM up GROUP BY id) t WHERE dir.id = t.id`)
	return err
}
