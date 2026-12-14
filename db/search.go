package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// PieceKind says what a Piece of a NameTerm matches.
type PieceKind uint8

const (
	// Literal matches its Text exactly (ignoring case).
	Literal PieceKind = iota
	// AnyRun matches any run of characters, none included ("*").
	AnyRun
	// AnyOne matches exactly one character ("?").
	AnyOne
)

// Piece is one part of a NameTerm. Text is only read for a Literal, and is taken as plain text:
// no character in it is an operator or a wildcard.
type Piece struct {
	Kind PieceKind
	Text string
}

// NameTerm is one test on a name (a file or directory basename), ignoring case. With only
// Literal pieces the name has to contain the text, start with it (AnchorStart) or end with it
// (AnchorEnd); a term with an AnyRun or AnyOne piece has to match the whole name, and the
// anchors mean nothing. Not negates the test. A term with no pieces is ignored.
type NameTerm struct {
	Pieces                 []Piece
	AnchorStart, AnchorEnd bool
	Not                    bool
}

// SearchQuery is one name search of the index.
type SearchQuery struct {
	// Groups are the name tests, all of which must hold (AND); a group holds when any of its
	// terms does (OR). Without FTS, no group at all finds nothing.
	Groups [][]NameTerm
	// FTS, when set, replaces Groups: an FTS5 query on file names (words, prefix*, "phrases",
	// AND/OR/NOT), ignoring case and diacritics. It matches files only, so Dirs is ignored. A
	// syntax error comes back as the error of Search.
	FTS string
	// Scopes are the dirs searched, with everything below them (never the dir's own name). None,
	// or one that is "/", searches the whole index. Dirs the index lacks add nothing: when none
	// is known, nothing is found.
	Scopes []string
	// Files and Dirs choose what is matched.
	Files, Dirs bool
	// IncludeHidden keeps names that start with a dot; without it they are left out.
	IncludeHidden bool
	// Keep, when set, is asked about the path of every candidate in name order, before the
	// limit counts it; false drops the candidate. For filters the index cannot do, such as depth.
	Keep func(path string) bool
	// Limit is how many results to return at most (0: all). One more is read to tell the caller
	// that there were more.
	Limit int
}

// Search matches names in one read transaction, so a prune running meanwhile cannot take a dir
// from under the paths built from it. Files and dirs are merged, sorted by lowered name and then
// path, and cut at Limit with truncated set when more matched. A cancelled ctx comes back as
// ctx.Err().
//
// Search never builds the dir tree of a whole-index search, narrows by the trigram index when a
// term has a literal of three characters, and stops reading after Limit+1 rows of each kind.
func (d *DB) Search(ctx context.Context, q SearchQuery) (found []Found, truncated bool, err error) {
	groups := compileGroups(q.Groups)
	if q.FTS == "" && len(groups) == 0 {
		return nil, false, nil
	}
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	whole, ids, err := searchScope(tx, q.Scopes)
	if err != nil || (!whole && len(ids) == 0) {
		return nil, false, err
	}
	run := &searchRun{ctx: ctx, tx: tx, q: q, terms: groups, parts: map[int64][]string{}}
	if !whole {
		list, _ := json.Marshal(ids)
		run.scope = string(list)
	}
	if q.Files {
		if found, err = run.query(false); err != nil {
			return nil, false, err
		}
	}
	if q.Dirs && q.FTS == "" {
		dirs, err := run.query(true)
		if err != nil {
			return nil, false, err
		}
		found = append(found, dirs...)
	}
	slices.SortStableFunc(found, func(a, b Found) int {
		if c := strings.Compare(Lower(a.Name), Lower(b.Name)); c != 0 {
			return c
		}
		return strings.Compare(a.Path, b.Path)
	})
	if q.Limit > 0 && len(found) > q.Limit {
		found, truncated = found[:q.Limit], true
	}
	return found, truncated, nil
}

// searchScope resolves the dirs a search covers: whole (the index root, no tree needed) or the
// ids of the scope dirs the index knows.
func searchScope(q querier, scopes []string) (whole bool, ids []int64, err error) {
	if len(scopes) == 0 || slices.Contains(scopes, "/") {
		return true, nil, nil
	}
	for _, dir := range scopes {
		id, ok, err := dirByPath(q, dir)
		if err != nil {
			return false, nil, err
		}
		if ok && id != nil {
			ids = append(ids, *id)
		}
	}
	return false, ids, nil
}

// searchRun is one Search's state: the transaction, the compiled terms and the dir paths
// resolved so far.
type searchRun struct {
	ctx   context.Context
	tx    *sql.Tx
	q     SearchQuery
	terms termGroups
	scope string // JSON array of the scope dir ids; "" = the whole index
	parts map[int64][]string
}

// query runs the file query (dirs false) or the dir query and returns the first Limit+1 rows
// that pass Keep, in name order.
func (r *searchRun) query(dirs bool) ([]Found, error) {
	var args []any
	arg := func(v any) string {
		args = append(args, v)
		return "?" + strconv.Itoa(len(args))
	}
	var sb strings.Builder
	var conds []string
	if r.scope != "" {
		// ponytail: the tree below a scope of 100k+ dirs takes a second or two to build, for
		// each of the two queries. Build it once into a temp table if that shows up slow.
		sb.WriteString("WITH RECURSIVE dir_tree(id) AS (SELECT value FROM json_each(" + arg(r.scope) + ") " +
			"UNION ALL SELECT d.id FROM dir d JOIN dir_tree t ON d.parent_id = t.id) ")
	}
	col := "i.filename_lower"
	if dirs {
		col = "d.name_lower"
		sb.WriteString("SELECT d.id, d.name FROM dir d WHERE ")
		conds = append(conds, "d.parent_id IS NOT NULL") // the "/" row is not a name
		if r.scope != "" {
			conds = append(conds, "d.parent_id IN (SELECT id FROM dir_tree)") // below a scope root, never the root itself
		}
	} else {
		sb.WriteString("SELECT i.dir_id, i.filename, i.size FROM instance i WHERE ")
		if r.scope != "" {
			conds = append(conds, "i.dir_id IN (SELECT id FROM dir_tree)")
		}
	}
	if r.q.FTS != "" {
		conds = append(conds, "i.id IN (SELECT rowid FROM instance_words WHERE instance_words MATCH "+arg(r.q.FTS)+")")
	} else {
		conds = append(conds, r.terms.where(col, arg))
		if match, ok := r.terms.trigram(); ok && !dirs {
			conds = append(conds, "i.id IN (SELECT rowid FROM instance_trigram WHERE instance_trigram MATCH "+arg(match)+")")
		}
	}
	if !r.q.IncludeHidden {
		conds = append(conds, col+" NOT LIKE '.%'")
	}
	sb.WriteString(strings.Join(conds, " AND "))
	if dirs {
		sb.WriteString(" ORDER BY d.name_lower, d.id")
	} else {
		sb.WriteString(" ORDER BY i.filename_lower, i.id")
	}
	rows, err := r.tx.QueryContext(r.ctx, sb.String(), args...)
	if err != nil {
		return nil, r.fail(err)
	}
	defer func() { _ = rows.Close() }()
	var out []Found
	for (r.q.Limit <= 0 || len(out) <= r.q.Limit) && rows.Next() {
		f := Found{IsDir: dirs, Hashed: true}
		var id int64
		if dirs {
			err = rows.Scan(&id, &f.Name)
		} else {
			err = rows.Scan(&id, &f.Name, &f.Size)
		}
		if err != nil {
			return nil, r.fail(err)
		}
		parts, err := r.dirParts(id)
		if err != nil {
			return nil, r.fail(err)
		}
		if !dirs {
			parts = append(slices.Clone(parts), f.Name)
		}
		f.Path = JoinParts(parts)
		if r.q.Keep == nil || r.q.Keep(f.Path) {
			out = append(out, f)
		}
	}
	return out, r.fail(rows.Err())
}

// fail is err, or the ctx error when the search was cancelled (the driver's own text for an
// interrupted statement is not one).
func (r *searchRun) fail(err error) error {
	if err != nil && r.ctx.Err() != nil {
		return r.ctx.Err()
	}
	return err
}

// dirParts is the path components of dir id, memoised with its ancestors.
func (r *searchRun) dirParts(id int64) ([]string, error) {
	if p, ok := r.parts[id]; ok {
		return p, nil
	}
	var chain []int64
	var names []string
	var base []string
	for cur := id; ; {
		if p, ok := r.parts[cur]; ok {
			base = p
			break
		}
		var name string
		var parent sql.NullInt64
		if err := r.tx.QueryRowContext(r.ctx, "SELECT name, parent_id FROM dir WHERE id = ?", cur).Scan(&name, &parent); err != nil {
			return nil, err
		}
		chain, names = append(chain, cur), append(names, name)
		if !parent.Valid {
			break
		}
		cur = parent.Int64
	}
	for i := len(chain) - 1; i >= 0; i-- {
		base = append(slices.Clone(base), names[i])
		r.parts[chain[i]] = base
	}
	return r.parts[id], nil
}

// likeTerm is one compiled name test: a LIKE pattern on the lowered name (ESCAPE '\'), negated
// or not, and the literal runs of the pattern (lowered, split at wildcards), which the trigram
// index can look up.
type likeTerm struct {
	pattern string
	runs    []string
	not     bool
}

// termGroups are a search's compiled name tests: every group must hold (AND), a group holds when
// any of its terms does (OR).
type termGroups [][]likeTerm

// compileGroups compiles groups, leaving out terms with no pieces and the groups they empty.
func compileGroups(groups [][]NameTerm) termGroups {
	var out termGroups
	for _, alts := range groups {
		var g []likeTerm
		for _, t := range alts {
			if lt, ok := compileTerm(t); ok {
				g = append(g, lt)
			}
		}
		if len(g) > 0 {
			out = append(out, g)
		}
	}
	return out
}

// compileTerm builds the LIKE pattern: text is lowered like the stored name_lower columns, % _ \
// are escaped, AnyRun and AnyOne become wildcards. Without wildcards the name only has to
// contain the text, start with it (AnchorStart) or end with it (AnchorEnd); with wildcards the
// pattern is the whole name.
func compileTerm(t NameTerm) (likeTerm, bool) {
	if len(t.Pieces) == 0 {
		return likeTerm{}, false
	}
	var pat, run strings.Builder
	var runs []string
	endRun := func() {
		if run.Len() > 0 {
			runs = append(runs, run.String())
			run.Reset()
		}
	}
	wild := false
	for _, p := range t.Pieces {
		switch p.Kind {
		case AnyRun, AnyOne:
			wild = true
			if p.Kind == AnyRun {
				pat.WriteByte('%')
			} else {
				pat.WriteByte('_')
			}
			endRun()
		default:
			for _, r := range p.Text {
				if strings.ContainsRune(`\%_`, r) {
					pat.WriteByte('\\')
				}
				l := Lower(string(r))
				pat.WriteString(l)
				run.WriteString(l)
			}
		}
	}
	endRun()
	s := pat.String()
	if !wild {
		if !t.AnchorStart {
			s = "%" + s
		}
		if !t.AnchorEnd {
			s += "%"
		}
	}
	return likeTerm{pattern: s, runs: runs, not: t.Not}, true
}

// where is the SQL condition on column col (a lowered name) for all groups; arg binds a value and
// returns its placeholder. "" when there are no groups.
func (g termGroups) where(col string, arg func(any) string) string {
	ands := make([]string, 0, len(g))
	for _, alts := range g {
		ors := make([]string, 0, len(alts))
		for _, t := range alts {
			op := "LIKE"
			if t.not {
				op = "NOT LIKE"
			}
			ors = append(ors, col+" "+op+" "+arg(t.pattern)+` ESCAPE '\'`)
		}
		ands = append(ands, "("+strings.Join(ors, " OR ")+")")
	}
	return strings.Join(ands, " AND ")
}

// trigramMinRun is the shortest literal run the trigram index can look up.
const trigramMinRun = 3

// trigram is an instance_trigram MATCH expression that every name satisfying the groups also
// satisfies (ok false when no group can give one). The index has detail=none, so it holds no
// phrases: the expression is quoted 3-character tokens, ANDed within an alternative, the
// alternatives ORed. It is a pre-filter; the LIKE conditions do the exact check. The group used
// is the one whose alternatives all have the longest literal run.
func (g termGroups) trigram() (match string, ok bool) {
	best, bestScore := -1, trigramMinRun-1
	for gi, alts := range g {
		score := int(^uint(0) >> 1)
		for _, t := range alts {
			if t.not {
				score = 0
				break
			}
			score = min(score, longestRun(t.runs))
		}
		if score > bestScore {
			best, bestScore = gi, score
		}
	}
	if best < 0 {
		return "", false
	}
	var ors []string
	for _, t := range g[best] {
		seen := map[string]bool{}
		var ands []string
		for _, run := range t.runs {
			rs := []rune(run)
			for i := 0; i+trigramMinRun <= len(rs); i++ {
				tri := string(rs[i : i+trigramMinRun])
				if !seen[tri] {
					seen[tri] = true
					ands = append(ands, `"`+strings.ReplaceAll(tri, `"`, `""`)+`"`)
				}
			}
		}
		ors = append(ors, "("+strings.Join(ands, " AND ")+")")
	}
	return strings.Join(ors, " OR "), true
}

func longestRun(runs []string) int {
	n := 0
	for _, r := range runs {
		n = max(n, utf8.RuneCountInString(r))
	}
	return n
}
