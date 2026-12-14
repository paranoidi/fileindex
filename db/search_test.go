package db_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/paranoidi/fileindex/db"
	"github.com/paranoidi/fileindex/indextest"
)

func has(s string) db.NameTerm { return db.NameTerm{Pieces: []db.Piece{{Text: s}}} }
func not(s string) db.NameTerm { return db.NameTerm{Pieces: []db.Piece{{Text: s}}, Not: true} }

var (
	anyRun = db.Piece{Kind: db.AnyRun}
	anyOne = db.Piece{Kind: db.AnyOne}
)

func lit(s string) db.Piece { return db.Piece{Text: s} }

func and(groups ...[]db.NameTerm) [][]db.NameTerm { return groups }
func or(terms ...db.NameTerm) []db.NameTerm       { return terms }

// searchFixture indexes a range of names under /t.
func searchFixture(t *testing.T) *db.DB {
	t.Helper()
	d := indextest.New(t)
	for name, body := range map[string]string{
		"orchard/Sunset-Hill.jpg":          "a",
		"orchard/sunset-lake.png":          "b",
		"orchard/sunset-hill-2019.txt":     "c",
		"orchard/ÉCLAIR.txt":               "d",
		"orchard/50%_done.txt":             "e",
		"orchard/ab.txt":                   "f",
		"orchard/quartz/deep/pebble.txt":   "g",
		".hollow/ghost.txt":                "h",
		"orchard/.cellar/sunset-secret.md": "i",
		"sunset-dir/note.md":               "j",
	} {
		indextest.AddFile(t, d, "/t/"+name, body)
	}
	return d
}

// visible keeps paths with no dot-prefixed component, as a caller that hides hidden trees does.
func visible(p string) bool {
	return !slices.ContainsFunc(strings.Split(p, "/"), func(part string) bool { return strings.HasPrefix(part, ".") })
}

// paths runs q and returns the results as paths, a directory with a trailing "/".
func paths(t *testing.T, d *db.DB, q db.SearchQuery) ([]string, bool) {
	t.Helper()
	got, trunc, err := d.Search(context.Background(), q)
	if err != nil {
		t.Fatalf("Search(%+v): %v", q, err)
	}
	var out []string
	for _, f := range got {
		p := strings.TrimPrefix(f.Path, "/t/")
		if f.IsDir {
			p += "/"
		}
		out = append(out, p)
	}
	return out, trunc
}

func TestSearchTerms(t *testing.T) {
	d := searchFixture(t)
	check := func(groups [][]db.NameTerm, want ...string) {
		t.Helper()
		got, _ := paths(t, d, db.SearchQuery{Groups: groups, Files: true, Dirs: true, Scopes: []string{"/t"}, Keep: visible})
		if !slices.Equal(got, want) {
			t.Errorf("Search(%+v) = %q, want %q", groups, got, want)
		}
	}
	check(and(or(has("HILL"))), "orchard/sunset-hill-2019.txt", "orchard/Sunset-Hill.jpg")
	check(and(or(has("sunset")), or(has("hill"))), "orchard/sunset-hill-2019.txt", "orchard/Sunset-Hill.jpg")
	check(and(or(has("sunset")), or(has("hill")), or(not("2019"))), "orchard/Sunset-Hill.jpg")
	check(and(or(has("lake"), has("2019"))), "orchard/sunset-hill-2019.txt", "orchard/sunset-lake.png")
	check(and(or(has("hill"), has("lake")), or(not("2019"))), "orchard/Sunset-Hill.jpg", "orchard/sunset-lake.png")
	check(and(or(db.NameTerm{Pieces: []db.Piece{lit("sunset-l")}, AnchorStart: true})), "orchard/sunset-lake.png")
	check(and(or(db.NameTerm{Pieces: []db.Piece{lit(".png")}, AnchorEnd: true})), "orchard/sunset-lake.png")
	check(and(or(db.NameTerm{Pieces: []db.Piece{lit("ab.txt")}, AnchorStart: true, AnchorEnd: true})), "orchard/ab.txt")
	check(and(or(has("ab"))), "orchard/ab.txt")                                                               // too short for the trigram index
	check(and(or(has("éclair"))), "orchard/ÉCLAIR.txt")                                                       // non-ASCII case folds
	check(and(or(has("ÉCLAIR"))), "orchard/ÉCLAIR.txt")                                                       //
	check(and(or(has("50%_done"))), "orchard/50%_done.txt")                                                   // % and _ are literal
	check(and(or(has("50_done"))))                                                                            //
	check(and(or(db.NameTerm{Pieces: []db.Piece{anyRun, lit("-hill."), anyRun}})), "orchard/Sunset-Hill.jpg") // a wildcard term is the whole name
	check(and(or(db.NameTerm{Pieces: []db.Piece{lit("sunset-h"), anyOne, lit("ll.jpg")}})), "orchard/Sunset-Hill.jpg")
	check(and(or(has("sunset-hill 2019"))))
	check(and(or(has("sunset"))), "sunset-dir/", "orchard/sunset-hill-2019.txt", "orchard/Sunset-Hill.jpg", "orchard/sunset-lake.png")
	check(and(or(not("sunset"), has("zzz")), or(has("txt"))), "orchard/50%_done.txt", "orchard/ab.txt", "orchard/quartz/deep/pebble.txt", "orchard/ÉCLAIR.txt")
	check(nil)
	check(and(or()))
	check(and(or(db.NameTerm{})))
}

func TestSearchFilesOrDirsOnly(t *testing.T) {
	d := searchFixture(t)
	sunset := and(or(has("sunset")))
	for _, c := range []struct {
		files, dirs bool
		want        []string
	}{
		{true, false, []string{"orchard/sunset-hill-2019.txt", "orchard/Sunset-Hill.jpg", "orchard/sunset-lake.png", "orchard/.cellar/sunset-secret.md"}},
		{false, true, []string{"sunset-dir/"}},
		{false, false, nil},
	} {
		got, _ := paths(t, d, db.SearchQuery{Groups: sunset, Files: c.files, Dirs: c.dirs})
		if !slices.Equal(got, c.want) {
			t.Errorf("files %v dirs %v = %q, want %q", c.files, c.dirs, got, c.want)
		}
	}
}

func TestSearchFTS(t *testing.T) {
	d := searchFixture(t)
	check := func(fts string, want ...string) {
		t.Helper()
		got, _ := paths(t, d, db.SearchQuery{FTS: fts, Files: true, Dirs: true})
		if !slices.Equal(got, want) { // dirs are never matched by FTS
			t.Errorf("FTS %q = %q, want %q", fts, got, want)
		}
	}
	check("sunset hill", "orchard/sunset-hill-2019.txt", "orchard/Sunset-Hill.jpg")
	check("sunset NOT hill", "orchard/sunset-lake.png", "orchard/.cellar/sunset-secret.md")
	check("dir")
	if _, _, err := d.Search(context.Background(), db.SearchQuery{FTS: `"unbalanced`, Files: true}); err == nil {
		t.Fatal("an FTS syntax error must be returned")
	}
	// Groups are not syntax: any text is matched as it is
	if _, _, err := d.Search(context.Background(), db.SearchQuery{Groups: and(or(has(`"unbalanced`))), Files: true}); err != nil {
		t.Fatalf("a name test has no syntax errors: %v", err)
	}
}

func TestSearchCancelled(t *testing.T) {
	d := searchFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := d.Search(ctx, db.SearchQuery{Groups: and(or(has("sunset"))), Files: true}); err != context.Canceled {
		t.Fatalf("cancelled Search = %v, want context.Canceled", err)
	}
}

func TestSearchMergesDirsAndCaps(t *testing.T) {
	d := searchFixture(t)
	q := db.SearchQuery{Groups: and(or(has("sunset"))), Files: true, Dirs: true}
	got, trunc := paths(t, d, q)
	// Sorted by lowered name: the dir sits among the files, not after them.
	want := []string{"sunset-dir/", "orchard/sunset-hill-2019.txt", "orchard/Sunset-Hill.jpg", "orchard/sunset-lake.png", "orchard/.cellar/sunset-secret.md"}
	if !slices.Equal(got, want) || trunc {
		t.Fatalf("sunset = %q (trunc %v), want %q", got, trunc, want)
	}
	// A cap keeps the first names of both kinds: the dir is not starved by the files.
	q.Limit = 5
	if got, trunc = paths(t, d, q); len(got) != 5 || trunc {
		t.Fatalf("limit 5 = %q trunc=%v", got, trunc)
	}
	q.Limit = 4
	if got, trunc = paths(t, d, q); !slices.Equal(got, want[:4]) || !trunc {
		t.Fatalf("limit 4 = %q trunc=%v, want the first four and truncated", got, trunc)
	}
	q = db.SearchQuery{Groups: and(or(has("t"))), Files: true, Dirs: true, Limit: 3}
	got, trunc = paths(t, d, q)
	if len(got) != 3 || !trunc {
		t.Fatalf("limit 3 = %q trunc=%v, want 3 and truncated", got, trunc)
	}
	q.Limit = 0
	if all, _ := paths(t, d, q); !slices.Equal(got, all[:3]) {
		t.Fatalf("capped %q is not the head of %q", got, all)
	}
}

func TestSearchScopesHiddenAndKeep(t *testing.T) {
	d := searchFixture(t)
	count := func(q db.SearchQuery) int {
		t.Helper()
		q.Files, q.Dirs = true, true
		got, _ := paths(t, d, q)
		return len(got)
	}
	txt := and(or(db.NameTerm{Pieces: []db.Piece{anyRun, lit(".txt")}}))
	// The whole index, however it is asked for.
	for _, scopes := range [][]string{nil, {"/"}, {"/t/absent", "/"}} {
		if n := count(db.SearchQuery{Groups: txt, Scopes: scopes}); n != 6 {
			t.Fatalf("whole index %q = %d, want 6", scopes, n)
		}
	}
	// IncludeHidden is about the name itself: ghost.txt is not hidden, only its dir is.
	if n := count(db.SearchQuery{Groups: txt, Keep: visible}); n != 5 {
		t.Fatalf("whole index, hidden dirs dropped by Keep = %d, want 5", n)
	}
	if n := count(db.SearchQuery{Groups: and(or(has(".cellar")))}); n != 0 {
		t.Fatalf("a hidden name without IncludeHidden = %d, want 0", n)
	}
	if n := count(db.SearchQuery{Groups: and(or(has(".cellar"))), IncludeHidden: true}); n != 1 {
		t.Fatalf("a hidden name with IncludeHidden = %d, want 1", n)
	}
	orchard := []string{"/t/orchard"}
	if n := count(db.SearchQuery{Groups: txt, Scopes: orchard}); n != 5 {
		t.Fatalf("orchard = %d, want 5", n)
	}
	// Keep is asked before the limit counts a candidate.
	deep := func(p string) bool { return strings.Count(strings.TrimPrefix(p, "/t/orchard/"), "/") == 0 }
	if n := count(db.SearchQuery{Groups: txt, Scopes: orchard, Keep: deep}); n != 4 {
		t.Fatalf("kept = %d, want 4", n)
	}
	got, trunc := paths(t, d, db.SearchQuery{Groups: txt, Scopes: orchard, Keep: deep, Files: true, Limit: 4})
	if len(got) != 4 || trunc {
		t.Fatalf("limit 4 over kept = %q, truncated %v: a dropped candidate must not use up the limit", got, trunc)
	}
	// A hidden dir as scope: its own name is not judged, what is below it is.
	if n := count(db.SearchQuery{Groups: and(or(has("sunset"))), Scopes: []string{"/t/orchard/.cellar"}}); n != 1 {
		t.Fatalf("inside a hidden scope = %d, want 1", n)
	}
	// An unknown dir searches nothing.
	if n := count(db.SearchQuery{Groups: and(or(has("sunset"))), Scopes: []string{"/t/absent"}}); n != 0 {
		t.Fatalf("unknown scope = %d, want 0", n)
	}
	// Nested scopes do not repeat a result, and a scope's own name is never a result.
	nested := db.SearchQuery{Groups: and(or(has("quartz"))), Scopes: []string{"/t/orchard", "/t/orchard/quartz"}, Files: true, Dirs: true}
	if got, _ := paths(t, d, nested); !slices.Equal(got, []string{"orchard/quartz/"}) {
		t.Fatalf("nested scopes = %q", got)
	}
	nested.Groups = and(or(has("deep")))
	if got, _ := paths(t, d, nested); !slices.Equal(got, []string{"orchard/quartz/deep/"}) {
		t.Fatalf("nested scopes, deep = %q", got)
	}
	if got, _ := paths(t, d, db.SearchQuery{Groups: and(or(has("orchard"))), Scopes: orchard, Files: true, Dirs: true}); len(got) != 0 {
		t.Fatalf("a scope matched itself: %q", got)
	}
	// An unknown scope next to a known one still searches the known one.
	mixed := db.SearchQuery{Groups: and(or(has("lake"))), Scopes: []string{"/t/absent", "/t/orchard"}, Files: true}
	if got, _ := paths(t, d, mixed); !slices.Equal(got, []string{"orchard/sunset-lake.png"}) {
		t.Fatalf("mixed scopes = %q", got)
	}
}
