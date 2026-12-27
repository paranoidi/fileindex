package db_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/paranoidi/fileindex/db"
	"github.com/paranoidi/fileindex/indextest"
	"github.com/paranoidi/fileindex/internal/dbaccess"
)

func TestPathParts(t *testing.T) {
	for in, want := range map[string][]string{
		"/a/b":      {"/", "a", "b"},
		"/a/b/":     {"/", "a", "b"},
		"a//b/./c":  {"a", "b", "c"},
		"a/../b":    {"a", "..", "b"},
		"//x/y":     {"//", "x", "y"},
		"///x":      {"/", "x"},
		"/":         {"/"},
		"photos/24": {"photos", "24"},
	} {
		if got := db.PathParts(in); !reflect.DeepEqual(got, want) {
			t.Errorf("PathParts(%q) = %q, want %q", in, got, want)
		}
	}
	if got := db.JoinParts([]string{"/", "m", "a_b"}); got != "/m/a_b" {
		t.Errorf("JoinParts = %q", got)
	}
}

func TestLower(t *testing.T) {
	if got := db.Lower("İSTANBUL Ä"); got != "i̇stanbul ä" {
		t.Errorf("got %q", got)
	}
}

func TestParseSize(t *testing.T) {
	ok := map[string]int64{
		"100": 100, "1024": 1024, "100B": 100, "100b": 100,
		"10K": 10240, "10k": 10240, "10KiB": 10240, "10kib": 10240, "10KB": 10000, "10kb": 10000,
		"5M": 5 << 20, "5MiB": 5 << 20, "5MB": 5e6, "1G": 1 << 30, "1GB": 1e9, "2T": 2 << 40, "2TB": 2e12,
		"1.5K": 1536, "2.5MB": 2500000, "0.5G": 536870912, " 10K ": 10240, " 5MB ": 5000000,
		"10 KB": 10000, ".5K": 512, "0.1KB": 100,
	}
	for in, want := range ok {
		if got, err := db.ParseSize(in); err != nil || got != want {
			t.Errorf("ParseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	bad := map[string]string{
		"":      "Invalid size format: ",
		"abc":   "Invalid size format: ABC",
		"KB":    "Invalid size format: KB",
		"-5":    "Invalid size format: -5",
		"10XB":  "Unknown size unit: XB in 10XB",
		"1e3":   "Unknown size unit: E3 in 1E3",
		"1.2.3": "Invalid numeric value in size: 1.2.3",
		".":     "Invalid numeric value in size: .",
	}
	for in, want := range bad {
		if _, err := db.ParseSize(in); err == nil || err.Error() != want {
			t.Errorf("ParseSize(%q) err = %v, want %q", in, err, want)
		}
	}
}

func TestFormatSize(t *testing.T) {
	for in, want := range map[int64]string{
		0: "0 bytes", 100: "100 bytes", 1023: "1023 bytes", 1024: "1.00 KiB", 10240: "10.00 KiB",
		1 << 20: "1.00 MiB", 1 << 30: "1.00 GiB", 3 << 40: "3.00 TiB", 1048575: "1024.00 KiB",
		1500 << 40: "1500.00 TiB", -5: "-5 bytes",
	} {
		if got := db.FormatSize(in); got != want {
			t.Errorf("FormatSize(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestResolve(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	os.Mkdir(filepath.Join(dir, "real"), 0o755)
	os.Symlink(filepath.Join(dir, "real"), filepath.Join(dir, "link"))
	for in, want := range map[string]string{
		filepath.Join(dir, "link", "missing", "x"):    filepath.Join(dir, "real", "missing", "x"),
		filepath.Join(dir, "real", "..", "link"):      filepath.Join(dir, "real"),
		filepath.Join(dir, "gone", "..", "real", "."): filepath.Join(dir, "real"),
	} {
		if got, err := db.Resolve(in); err != nil || got != want {
			t.Errorf("Resolve(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

func TestInitSchema(t *testing.T) {
	d := indextest.New(t)
	var n int
	d.QueryRow("SELECT COUNT(*) FROM sqlite_master").Scan(&n)
	if n != 37 { // 12 tables + 7 indexes + 6 autoindexes + 2 FTS tables, their 7 shadow tables, 3 triggers
		t.Errorf("sqlite_master rows = %d, want 37", n)
	}
	var mode string
	d.QueryRow("PRAGMA journal_mode").Scan(&mode)
	if mode != "wal" {
		t.Errorf("journal_mode = %q", mode)
	}
	if err := d.Init(); err != nil {
		t.Errorf("second Init: %v", err)
	}
}

func TestOpenKeepsJournalMode(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.db")
	indextest.Init(t, p).Close()
	// a fresh handle: WAL cannot be left while another connection is open
	d, err := db.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	d.Exec("PRAGMA journal_mode = DELETE")
	d.Close()
	d2, err := db.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	if _, err := d2.Stats(); err != nil {
		t.Fatal(err)
	}
	var mode string
	d2.QueryRow("PRAGMA journal_mode").Scan(&mode)
	if mode != "delete" {
		t.Errorf("journal_mode = %q after Open", mode)
	}
}

func TestRequireSchema(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.RequireSchema(); err != db.ErrNotInitialised {
		t.Errorf("got %v", err)
	}
	if err := d.Init(); err != nil {
		t.Fatal(err)
	}
	if err := d.RequireSchema(); err != nil {
		t.Errorf("got %v", err)
	}
}

func TestDirs(t *testing.T) {
	d := indextest.New(t)
	photos, err := db.GetOrCreateDir(d, nil, "photos")
	if err != nil {
		t.Fatal(err)
	}
	y2024, _ := db.GetOrCreateDir(d, &photos, "2024")
	if y2024 == photos {
		t.Fatal("child id equals parent id")
	}
	if again, _ := db.GetOrCreateDir(d, nil, "photos"); again != photos {
		t.Errorf("GetOrCreateDir not idempotent: %d vs %d", again, photos)
	}

	if id, found, _ := db.DirByPath(d, "photos/2024"); !found || *id != y2024 {
		t.Errorf("DirByPath(photos/2024) = %v, %v", id, found)
	}
	if _, found, _ := db.DirByPath(d, "photos/2025"); found {
		t.Error("DirByPath(photos/2025) found")
	}
	if id, found, _ := db.DirByPath(d, "."); found || id != nil {
		t.Error("DirByPath(.) should be the virtual root")
	}

	if p, _ := db.BuildDirPath(d, &y2024); p != "photos/2024" {
		t.Errorf("BuildDirPath = %q", p)
	}
	if p, _ := db.BuildDirPath(d, nil); p != "" {
		t.Errorf("BuildDirPath(nil) = %q", p)
	}
	missing := int64(999)
	if _, err := db.BuildDirPath(d, &missing); err == nil || err.Error() != "Directory id 999 not found in database" {
		t.Errorf("BuildDirPath(999) err = %v", err)
	}

	abs, _ := db.GetOrCreatePath(d, "/m/a_b")
	if p, _ := db.BuildFilePath(d, abs, "x.jpg"); p != "/m/a_b/x.jpg" {
		t.Errorf("BuildFilePath = %q", p)
	}
	if p, _ := db.BuildFilePath(d, nil, "x.jpg"); p != "x.jpg" {
		t.Errorf("BuildFilePath(nil) = %q", p)
	}

	ids, _ := db.TreeIDs(d, &photos, true)
	if !reflect.DeepEqual(ids, []int64{photos, y2024}) {
		t.Errorf("TreeIDs = %v", ids)
	}
	ids, _ = db.TreeIDs(d, &photos, false)
	if !reflect.DeepEqual(ids, []int64{y2024}) {
		t.Errorf("TreeIDs excl. self = %v", ids)
	}
	if ids, _ := db.TreeIDs(d, nil, true); ids != nil {
		t.Errorf("TreeIDs(nil) = %v", ids)
	}
}

func TestDeleteOrphanedFiles(t *testing.T) {
	d := indextest.New(t)
	indextest.AddFile(t, d, "/m/keep/x.jpg", "x")
	gone := indextest.AddFile(t, d, "/m/gone/y.jpg", "y")
	d.Exec("DELETE FROM instance WHERE id = ?", gone)
	n, err := d.DeleteOrphanedFiles()
	if err != nil || n != 1 {
		t.Errorf("DeleteOrphanedFiles = %d, %v", n, err)
	}
	if _, found, _ := db.DirByPath(d, "/m/gone"); !found {
		t.Error("/m/gone was deleted with its file")
	}
}

func TestRecordDirs(t *testing.T) {
	d := indextest.New(t)
	if err := d.RecordDirs([]string{"/m", "/m/empty", "/m/empty/deeper", "/other/x"}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/m/empty/deeper", "/other/x"} {
		if _, found, _ := db.DirByPath(d, p); !found {
			t.Errorf("%s not recorded", p)
		}
	}
	// recording again finds the same rows
	before, _ := d.Stats()
	if err := d.RecordDirs([]string{"/m", "/m/empty"}); err != nil {
		t.Fatal(err)
	}
	if after, _ := d.Stats(); after.Dirs != before.Dirs {
		t.Errorf("dirs %d -> %d", before.Dirs, after.Dirs)
	}
}

func TestForeignKeysOn(t *testing.T) {
	d := indextest.New(t)
	indextest.AddFile(t, d, "/m/x.jpg", "x")
	if _, err := d.Exec("DELETE FROM dir"); err != nil {
		t.Fatal(err)
	}
	var n int
	d.QueryRow("SELECT COUNT(*) FROM instance").Scan(&n)
	if n != 0 {
		t.Errorf("instances left after deleting dirs: %d (cascade off?)", n)
	}
}

func TestMtimeNanos(t *testing.T) {
	for name, tc := range map[string]struct {
		in   time.Time
		want int64
	}{
		"epoch":       {time.Unix(0, 0), 0},
		"nanosecond":  {time.Unix(1700000000, 123456789), 1700000000123456789},
		"before 1970": {time.Unix(-5, 250), -5*1_000_000_000 + 250},
		"max":         {time.Unix(0, math.MaxInt64), math.MaxInt64},
		"min":         {time.Unix(0, math.MinInt64), math.MinInt64},
		"min edge":    {time.Unix(-9223372037, 200000000), math.MinInt64 + 54775808},
		"below edge":  {time.Unix(-9223372037, 100000000), math.MinInt64},
		"max edge":    {time.Unix(9223372036, 854775807), math.MaxInt64},
		"above edge":  {time.Unix(9223372036, 854775808), math.MaxInt64},
		"year 3000":   {time.Date(3000, 1, 1, 0, 0, 0, 5, time.UTC), math.MaxInt64},
		"year 1000":   {time.Date(1000, 1, 1, 0, 0, 0, 5, time.UTC), math.MinInt64},
		"year 1":      {time.Time{}, math.MinInt64},
	} {
		if got := db.MtimeNanos(tc.in); got != tc.want {
			t.Errorf("%s: MtimeNanos = %d, want %d", name, got, tc.want)
		}
	}
	// the zone does not matter, only the instant
	if db.MtimeNanos(time.Date(2024, 1, 2, 3, 4, 5, 6, time.FixedZone("x", 7200))) != db.MtimeNanos(time.Date(2024, 1, 2, 1, 4, 5, 6, time.UTC)) {
		t.Error("same instant, different nanos")
	}
}

// localZone makes loc the process's local zone for the test.
func localZone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Skip("no tzdata:", err)
	}
	old := time.Local
	time.Local = loc
	t.Cleanup(func() { time.Local = old })
	return loc
}

// During a DST fall-back the wall clock repeats; both occurrences of 03:30
// must still be recognised as the recorded mtime.
func TestSameMtimeAcrossDSTFallBack(t *testing.T) {
	loc := localZone(t, "Europe/Helsinki")
	d := indextest.New(t)
	first := time.Date(2026, 10, 25, 0, 30, 0, 123456789, time.UTC) // 03:30 EEST
	second := first.Add(time.Hour)                                  // 03:30 EET
	if first.In(loc).Format("15:04") != second.In(loc).Format("15:04") {
		t.Fatalf("not a repeated wall time: %v %v", first.In(loc), second.In(loc))
	}
	if _, err := d.CommitDiscovered([]db.DiscoveredFile{
		{Dir: "/m", Name: "first", Size: 1, Mtime: first},
		{Dir: "/m", Name: "second", Size: 1, Mtime: second},
	}, nil); err != nil {
		t.Fatal(err)
	}
	rec, err := d.DirFiles("/m")
	if err != nil {
		t.Fatal(err)
	}
	if !rec["first"].Same(1, first) || !rec["second"].Same(1, second) {
		t.Errorf("recorded mtimes read as changed: %+v", rec)
	}
	if rec["first"].Same(1, second) || rec["first"].Same(1, first.Add(time.Nanosecond)) || rec["first"].Same(2, first) {
		t.Error("Same is too lenient")
	}
	files, _, err := d.ListDir("/m")
	if err != nil || len(files) != 2 || !files[0].Mtime.Equal(first) || !files[1].Mtime.Equal(second) {
		t.Errorf("ListDir = %+v, %v", files, err)
	}
}

// A whole-microsecond mtime, the precision of a pre-v15 record, matches a file
// whose mtime is within 1us of it, as the old text comparison did; a full
// nanosecond record matches only exactly.
func TestSameMicrosecondRecord(t *testing.T) {
	d := indextest.New(t)
	rec := time.Date(2025, 10, 30, 22, 34, 21, 81075000, time.UTC)
	exact := time.Date(2025, 10, 30, 22, 34, 21, 81075321, time.UTC)
	if _, err := d.CommitDiscovered([]db.DiscoveredFile{
		{Dir: "/m", Name: "old", Size: 1, Mtime: rec},
		{Dir: "/m", Name: "new", Size: 1, Mtime: exact},
	}, nil); err != nil {
		t.Fatal(err)
	}
	files, err := d.DirFiles("/m")
	if err != nil {
		t.Fatal(err)
	}
	for _, off := range []time.Duration{0, 321, 999, -999} {
		if !files["old"].Same(1, rec.Add(off)) {
			t.Errorf("microsecond record read as changed %v off", off)
		}
	}
	for _, off := range []time.Duration{1000, -1000, time.Second} {
		if files["old"].Same(1, rec.Add(off)) {
			t.Errorf("microsecond record matched %v off", off)
		}
	}
	if !files["new"].Same(1, exact) || files["new"].Same(1, exact.Add(1)) {
		t.Error("nanosecond record must match exactly")
	}
}

// Migration to v15 converts the text mtimes, read as local time, to Unix
// nanoseconds, and leaves NULL and unparseable ones NULL.
func TestMigrateV14(t *testing.T) {
	loc := localZone(t, "Europe/Helsinki")
	d := indextest.New(t)
	for _, n := range []string{"whole", "micro", "null", "junk"} {
		indextest.AddFile(t, d, "/m/"+n, n)
	}
	dbaccess.Exec(t, d, dbaccess.MtimeV14,
		"UPDATE instance SET mtime = '2024-01-02 03:04:05' WHERE filename = 'whole'",
		"UPDATE instance SET mtime = '2025-10-30 22:34:21.081075' WHERE filename = 'micro'",
		"UPDATE instance SET mtime = 'not a time' WHERE filename = 'junk'")
	if err := d.RequireSchema(); err != db.ErrOutdatedSchema {
		t.Fatalf("RequireSchema = %v", err)
	}
	var out strings.Builder
	if err := d.Upgrade(&out); err != nil || !strings.Contains(out.String(), "schema v15") {
		t.Fatalf("Upgrade: %v, %q", err, out.String())
	}
	if err := d.RequireSchema(); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"whole": time.Date(2024, 1, 2, 3, 4, 5, 0, loc).UnixNano(),
		"micro": time.Date(2025, 10, 30, 22, 34, 21, 81075000, loc).UnixNano(),
		"null":  nil, "junk": nil,
	}
	rows, err := d.Query("SELECT filename, mtime, typeof(mtime) FROM instance")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var name, typ string
		var m sql.NullInt64
		if err := rows.Scan(&name, &m, &typ); err != nil {
			t.Fatal(err)
		}
		n++
		if w := want[name]; w == nil && (m.Valid || typ != "null") || w != nil && (!m.Valid || m.Int64 != w.(int64) || typ != "integer") {
			t.Errorf("%s: mtime %v (%s), want %v", name, m, typ, w)
		}
	}
	if n != 4 {
		t.Errorf("%d instances", n)
	}
	var decl string
	if err := d.QueryRow("SELECT type FROM pragma_table_info('instance') WHERE name = 'mtime'").Scan(&decl); err != nil || decl != "INTEGER" {
		t.Errorf("mtime column type %q, %v", decl, err)
	}
	ftsIntegrity(t, d, "migration")
}

// Prune commits every PruneBatch deletions; with a batch of 1 every commit
// boundary is crossed, and the result must match one big transaction.
func TestPruneDirBatches(t *testing.T) {
	defer func(n int64) { *db.PruneBatch = n }(*db.PruneBatch)
	type result struct {
		out                  string
		files, dirs          int64
		instances, dirsTotal int
	}
	prune := func(batch int64) result {
		*db.PruneBatch = batch
		d := indextest.New(t)
		root := t.TempDir()
		for _, p := range []string{"keep.jpg", "gone1.jpg", "gone2.jpg", "sub/x.jpg", "sub/deep/y.jpg", "empty/z.jpg"} {
			full := filepath.Join(root, p)
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(p), 0o644); err != nil {
				t.Fatal(err)
			}
			indextest.AddFile(t, d, full, p)
		}
		for _, p := range []string{"gone1.jpg", "gone2.jpg", "sub", "empty/z.jpg"} {
			if err := os.RemoveAll(filepath.Join(root, p)); err != nil {
				t.Fatal(err)
			}
		}
		var out strings.Builder
		var r result
		var err error
		if r.files, r.dirs, err = d.PruneDir(context.Background(), root, nil, logTo(&out), nil); err != nil {
			t.Fatal(err)
		}
		r.out = strings.ReplaceAll(out.String(), root, "ROOT")
		d.QueryRow("SELECT COUNT(*) FROM instance").Scan(&r.instances)
		d.QueryRow("SELECT COUNT(*) FROM dir").Scan(&r.dirsTotal)
		return r
	}
	one, big := prune(1), prune(1000)
	if one != big {
		t.Errorf("batch 1: %+v\nbatch 1000: %+v", one, big)
	}
	if one.files != 5 || one.instances != 1 {
		t.Errorf("removed %d files, %d instances left", one.files, one.instances)
	}
}

// Prune trusts one ReadDir per dir; symlinked dirs, dirs replaced by files and
// unlistable dirs must behave as they did with a stat per record.
func TestPruneDirListing(t *testing.T) {
	d := indextest.New(t)
	root := t.TempDir()
	add := func(p string) string {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(p), 0o644); err != nil {
			t.Fatal(err)
		}
		indextest.AddFile(t, d, full, p)
		return full
	}
	add("keep.jpg")
	add("real/a.jpg")
	add("link/a.jpg") // recorded under link/, which becomes a symlink to real/
	add("nowfile/b.jpg")
	add("real/gone 1.jpg")
	add("real/gone 2.jpg")
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.RemoveAll(filepath.Join(root, "link")))
	must(os.Symlink(filepath.Join(root, "real"), filepath.Join(root, "link")))
	must(os.RemoveAll(filepath.Join(root, "nowfile")))
	must(os.WriteFile(filepath.Join(root, "nowfile"), []byte("x"), 0o644))
	must(os.Remove(filepath.Join(root, "real", "gone 1.jpg")))
	must(os.Remove(filepath.Join(root, "real", "gone 2.jpg")))

	var out strings.Builder
	files, dirs, err := d.PruneDir(context.Background(), root, nil, logTo(&out), nil)
	must(err)
	if files != 3 || dirs != 1 || !strings.Contains(out.String(), "nowfile") ||
		!strings.Contains(out.String(), "gone 1.jpg") || !strings.Contains(out.String(), "gone 2.jpg") {
		t.Errorf("removed %d files, %d dirs:\n%s", files, dirs, out.String())
	}
	ftsIntegrity(t, d, "prune")

	if os.Geteuid() == 0 {
		return // root lists anything
	}
	locked := filepath.Dir(add("locked/c.jpg"))
	must(os.Chmod(locked, 0))
	defer os.Chmod(locked, 0o755)
	if _, _, err := d.PruneDir(context.Background(), root, nil, logTo(&out), nil); err == nil {
		t.Error("unreadable dir: want error, as with per-file stat")
	}
}

// ftsIntegrity fails the test unless both FTS indexes match instance.
func ftsIntegrity(t *testing.T, d *db.DB, when string) {
	t.Helper()
	for _, tbl := range []string{"instance_trigram", "instance_words"} {
		if _, err := d.Exec("INSERT INTO " + tbl + "(" + tbl + ", rank) VALUES ('integrity-check', 1)"); err != nil {
			t.Errorf("%s after %s: %v", tbl, when, err)
		}
	}
}

// pathsOf returns a func that joins find results' paths, failing t on error.
func pathsOf(t *testing.T) func([]db.Found, error) string {
	return func(found []db.Found, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		var s []string
		for _, f := range found {
			s = append(s, f.Path)
		}
		return strings.Join(s, " ")
	}
}

func TestFTSStaysInSync(t *testing.T) {
	paths := pathsOf(t)
	d := indextest.New(t)
	a := indextest.AddFile(t, d, "/m/holiday_beach.jpg", "a")
	indextest.AddFile(t, d, "/m/sub/Holiday-Snow.png", "b")
	ftsIntegrity(t, d, "insert")
	if got := paths(d.FindByWords("holiday", "/m")); got != "/m/sub/Holiday-Snow.png /m/holiday_beach.jpg" {
		t.Errorf("words: %q", got)
	}

	if err := d.MoveInstance(a, "/m", "winter_trip.jpg"); err != nil {
		t.Fatal(err)
	}
	ftsIntegrity(t, d, "rename")
	if got := paths(d.FindByWords("holiday", "/m")); got != "/m/sub/Holiday-Snow.png" {
		t.Errorf("words after rename: %q", got)
	}
	if got := paths(d.FindByName("*trip*", "/m", true, false)); got != "/m/winter_trip.jpg" {
		t.Errorf("trigram after rename: %q", got)
	}

	if _, err := d.Exec("DELETE FROM dir WHERE name = 'sub'"); err != nil { // cascades to the instance
		t.Fatal(err)
	}
	ftsIntegrity(t, d, "cascade delete")
	if got := paths(d.FindByWords("snow", "/m")); got != "" {
		t.Errorf("words after delete: %q", got)
	}
}

func TestMigrateV6(t *testing.T) {
	paths := pathsOf(t)
	d := indextest.New(t)
	indextest.AddFile(t, d, "/m/old_photo.jpg", "a")
	// turn it back into a v6 DB: no FTS objects, version 6
	dbaccess.Exec(t, d,
		"DROP TRIGGER instance_fts_ai", "DROP TRIGGER instance_fts_ad", "DROP TRIGGER instance_fts_au",
		dbaccess.FileTagsV10,
		"DROP TABLE instance_trigram", "DROP TABLE instance_words",
		"DELETE FROM schema_version", "INSERT INTO schema_version (version) VALUES (6)",
	)
	if err := d.RequireSchema(); err != db.ErrOutdatedSchema {
		t.Errorf("RequireSchema on v6: %v", err)
	}

	var out strings.Builder
	if err := d.Upgrade(&out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Migrating database to schema v7") {
		t.Errorf("no migration notice: %q", out.String())
	}
	if err := d.RequireSchema(); err != nil {
		t.Errorf("RequireSchema after migration: %v", err)
	}
	ftsIntegrity(t, d, "migration")
	if got := paths(d.FindByWords("photo", "/m")); got != "/m/old_photo.jpg" {
		t.Errorf("words after migration: %q", got)
	}
	if got := paths(d.FindByName("old*", "/m", true, false)); got != "/m/old_photo.jpg" {
		t.Errorf("find after migration: %q", got)
	}
	indextest.AddFile(t, d, "/m/new_photo.jpg", "b")
	ftsIntegrity(t, d, "insert after migration")
}

// logTo collects PruneDir's log lines as the CLI prints them.
func logTo(b *strings.Builder) func(string) {
	return func(m string) { b.WriteString(m + "\n") }
}

func TestFileInfoMtime(t *testing.T) {
	d := indextest.New(t)
	indextest.AddFile(t, d, "/m/garden/lantern.jpg", "lantern")
	r, found, err := d.FileInfo("/m/garden/lantern.jpg")
	if err != nil || !found || !r.Mtime.Equal(indextest.Mtime) || r.Size != 7 {
		t.Errorf("FileInfo = %+v, %v, %v", r, found, err)
	}
}

func TestRemoveInstance(t *testing.T) {
	d := indextest.New(t)
	indextest.AddFile(t, d, "/m/river/pebble.jpg", "pebble")
	indextest.AddFile(t, d, "/m/river/bank/willow.jpg", "willow")
	indextest.AddFile(t, d, "/m/meadow/clover.jpg", "clover")
	indextest.AddFile(t, d, "/m/meadow/clover-copy.jpg", "clover") // same file row
	indextest.AddFile(t, d, "/m/hill/top/cloud.jpg", "cloud")

	count := func(table string) (n int) {
		d.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n)
		return
	}
	dirExists := func(p string) bool {
		_, found, _ := db.DirByPath(d, p)
		return found
	}

	// File row still referenced by another instance is kept.
	files := count("file")
	r, err := d.RemoveInstance("/m/meadow/clover.jpg")
	if err != nil || r != (db.RemovedTree{Instances: 1}) || count("file") != files {
		t.Errorf("shared: %+v, %v, files %d", r, err, count("file"))
	}

	// Orphaned file row goes; the dirs left empty stay (they are still on disk).
	r, err = d.RemoveInstance("/m/hill/top/cloud.jpg")
	if err != nil || r != (db.RemovedTree{Instances: 1, Files: 1}) {
		t.Errorf("orphan: %+v, %v", r, err)
	}
	if !dirExists("/m/hill/top") {
		t.Error("/m/hill/top removed with cloud.jpg")
	}

	// Dir with another file or a subdir is kept.
	r, err = d.RemoveInstance("/m/river/pebble.jpg")
	if err != nil || r != (db.RemovedTree{Instances: 1, Files: 1}) || !dirExists("/m/river") {
		t.Errorf("subdir kept: %+v, %v", r, err)
	}
	r, err = d.RemoveInstance("/m/meadow/clover-copy.jpg")
	if err != nil || r.Files != 1 || r.Dirs != 0 || !dirExists("/m/meadow") {
		t.Errorf("last copy: %+v, %v", r, err)
	}

	for _, p := range []string{"/m/river/nothing.jpg", "/nowhere/nothing.jpg"} {
		if _, err := d.RemoveInstance(p); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("RemoveInstance(%q) = %v, want ErrNotExist", p, err)
		}
	}
}

// CommitScanBatch inserts new instances in one statement; counts, a path seen
// twice in a batch, and the FTS indexes must come out as with per-row inserts.
func TestCommitScanBatch(t *testing.T) {
	paths := pathsOf(t)
	d := indextest.New(t)
	f := func(dir, name, hash string) db.ScannedFile {
		return db.ScannedFile{Dir: dir, Name: name, Size: 1, Mtime: time.Unix(1700000000, 0),
			MD5: hash[:4], SHA256: hash, Sample: hash}
	}
	res, err := d.CommitScanBatch([]db.ScannedFile{
		f("/m", "holiday_beach.jpg", "aaaa1"), f("/m/sub", "snow day.png", "bbbb1"), f("/m", "holiday_beach.jpg", "cccc1"),
	})
	if err != nil || res.Added != 2 || res.Updated != 1 || len(res.Failed) != 0 {
		t.Fatalf("first batch: %+v, %v", res, err)
	}
	if res, err = d.CommitScanBatch([]db.ScannedFile{f("/m/sub", "snow day.png", "dddd1"), f("/m", "new.txt", "eeee1")}); err != nil || res.Added != 1 || res.Updated != 1 {
		t.Fatalf("second batch: %+v, %v", res, err)
	}
	ftsIntegrity(t, d, "scan batches")
	if got := paths(d.FindByWords("holiday OR snow", "/m")); got != "/m/holiday_beach.jpg /m/sub/snow day.png" {
		t.Errorf("words: %q", got)
	}
	var sha string
	if err := d.QueryRow("SELECT f.sha256 FROM instance i JOIN file f ON f.id = i.file_id WHERE i.filename = 'holiday_beach.jpg'").Scan(&sha); err != nil || sha != "cccc1" {
		t.Errorf("duplicate in batch: last should win, got %q, %v", sha, err)
	}
}

func TestFilesUnderMtime(t *testing.T) {
	d := indextest.New(t)
	indextest.AddFile(t, d, "/m/lantern/wick.jpg", "w")
	got, err := d.FilesUnder("/m/lantern", true)
	if err != nil || len(got) != 1 || !got[0].Mtime.Equal(indextest.Mtime) {
		t.Fatalf("FilesUnder = %+v, %v", got, err)
	}
}

// v7DDL is the part of schema v7 that migration to v8 touches or must keep.
const v7DDL = `
CREATE TABLE schema_version (version INTEGER PRIMARY KEY, applied_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP);
CREATE TABLE dir (id INTEGER PRIMARY KEY, parent_id INTEGER, name TEXT NOT NULL, name_lower TEXT NOT NULL,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP, last_seen TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (parent_id) REFERENCES dir(id) ON DELETE CASCADE, UNIQUE(parent_id, name));
CREATE TABLE file (id INTEGER PRIMARY KEY, md5 TEXT NOT NULL, sha256 TEXT NOT NULL, sha256_noexif_jpeg TEXT,
    sha256_8kb TEXT, filesize INTEGER NOT NULL, created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    last_seen TIMESTAMP DEFAULT CURRENT_TIMESTAMP, UNIQUE(md5));
CREATE TABLE instance (id INTEGER PRIMARY KEY, file_id INTEGER NOT NULL, dir_id INTEGER NOT NULL,
    filename TEXT NOT NULL, filename_lower TEXT NOT NULL, mtime TIMESTAMP,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP, last_seen TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (file_id) REFERENCES file(id) ON DELETE CASCADE,
    FOREIGN KEY (dir_id) REFERENCES dir(id) ON DELETE CASCADE, UNIQUE(dir_id, filename));
CREATE TABLE tag (id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE, created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    last_seen TIMESTAMP DEFAULT CURRENT_TIMESTAMP);
CREATE TABLE file_tag (tag_id INTEGER NOT NULL, instance_id INTEGER NOT NULL, created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (tag_id) REFERENCES tag(id) ON DELETE CASCADE,
    FOREIGN KEY (instance_id) REFERENCES instance(id) ON DELETE CASCADE, UNIQUE(tag_id, instance_id));
CREATE TABLE dir_tag (tag_id INTEGER NOT NULL, dir_id INTEGER, created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (tag_id) REFERENCES tag(id) ON DELETE CASCADE,
    FOREIGN KEY (dir_id) REFERENCES dir(id) ON DELETE CASCADE, UNIQUE(tag_id, dir_id));
CREATE VIRTUAL TABLE instance_trigram USING fts5(filename, content='instance', content_rowid='id',
    tokenize='trigram remove_diacritics 0', detail=none, columnsize=0);
CREATE VIRTUAL TABLE instance_words USING fts5(filename, content='instance', content_rowid='id',
    tokenize='unicode61 remove_diacritics 2');
CREATE TRIGGER instance_fts_ai AFTER INSERT ON instance BEGIN
    INSERT INTO instance_trigram(rowid, filename) VALUES (new.id, new.filename);
    INSERT INTO instance_words(rowid, filename) VALUES (new.id, new.filename);
END;
CREATE TRIGGER instance_fts_ad AFTER DELETE ON instance BEGIN
    INSERT INTO instance_trigram(instance_trigram, rowid, filename) VALUES ('delete', old.id, old.filename);
    INSERT INTO instance_words(instance_words, rowid, filename) VALUES ('delete', old.id, old.filename);
END;
CREATE TRIGGER instance_fts_au AFTER UPDATE OF filename ON instance BEGIN
    INSERT INTO instance_trigram(instance_trigram, rowid, filename) VALUES ('delete', old.id, old.filename);
    INSERT INTO instance_words(instance_words, rowid, filename) VALUES ('delete', old.id, old.filename);
    INSERT INTO instance_trigram(rowid, filename) VALUES (new.id, new.filename);
    INSERT INTO instance_words(rowid, filename) VALUES (new.id, new.filename);
END;
INSERT INTO schema_version (version) VALUES (7);
INSERT INTO dir (id, parent_id, name, name_lower) VALUES (1, NULL, '/', '/'), (2, 1, 'orchard', 'orchard');
INSERT INTO file (id, md5, sha256, filesize) VALUES (1, 'm1', 's1', 111), (2, 'm2', 's2', 222);
INSERT INTO instance (id, file_id, dir_id, filename, filename_lower, mtime) VALUES
    (5, 1, 2, 'Lantern.txt', 'lantern.txt', '2024-01-02 03:04:05'), (9, 2, 2, 'meadow.txt', 'meadow.txt', NULL);
INSERT INTO tag (id, name) VALUES (1, 'amber');
INSERT INTO file_tag (tag_id, instance_id) VALUES (1, 9);
INSERT INTO instance_trigram(instance_trigram) VALUES ('rebuild');
INSERT INTO instance_words(instance_words) VALUES ('rebuild');
`

// Migration to v8 keeps instance ids, tags and FTS, and takes size from the file row.
func TestMigrateV7(t *testing.T) {
	paths := pathsOf(t)
	d, err := db.Open(filepath.Join(t.TempDir(), "index.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	if _, err := d.Exec(v7DDL); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := d.Upgrade(&out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "schema v9") {
		t.Errorf("no migration notice: %q", out.String())
	}
	if err := d.RequireSchema(); err != nil {
		t.Fatal(err)
	}
	var sizes string
	if err := d.QueryRow("SELECT group_concat(id || ':' || size || ':' || file_id, ' ') FROM (SELECT * FROM instance ORDER BY id)").Scan(&sizes); err != nil || sizes != "5:111:1 9:222:2" {
		t.Errorf("instances = %q, %v", sizes, err)
	}
	var mtime sql.NullInt64
	if err := d.QueryRow("SELECT mtime FROM instance WHERE id = 5").Scan(&mtime); err != nil || mtime.Int64 != time.Date(2024, 1, 2, 3, 4, 5, 0, time.Local).UnixNano() {
		t.Errorf("v7 mtime = %v, %v", mtime, err)
	}
	var tagged int
	if err := d.QueryRow("SELECT COUNT(*) FROM content_tag WHERE sha256 = 's2'").Scan(&tagged); err != nil || tagged != 1 {
		t.Errorf("content_tag rows = %d, %v", tagged, err)
	}
	ftsIntegrity(t, d, "migration")
	if got := paths(d.FindByWords("lantern", "/orchard")); got != "/orchard/Lantern.txt" {
		t.Errorf("words after migration: %q", got)
	}
	if got := paths(d.FindByName("*eado*", "/orchard", true, false)); got != "/orchard/meadow.txt" {
		t.Errorf("trigram after migration: %q", got)
	}
	// file_id is nullable now, and the triggers survived
	if _, err := d.Exec("INSERT INTO instance (dir_id, filename, filename_lower, size) VALUES (2, 'orchid.txt', 'orchid.txt', 3)"); err != nil {
		t.Fatal(err)
	}
	ftsIntegrity(t, d, "insert after migration")
	if got := paths(d.FindByWords("orchid", "/orchard")); got != "/orchard/orchid.txt" {
		t.Errorf("words after insert: %q", got)
	}
}

// Unhashed instances are listed, never counted as duplicates, and removable.
func TestUnhashedInstances(t *testing.T) {
	d := indextest.New(t)
	indextest.AddFile(t, d, "/m/a.bin", "same")
	indextest.AddFile(t, d, "/m/b.bin", "same")
	if _, err := d.CommitDiscovered([]db.DiscoveredFile{{Dir: "/m", Name: "c.bin", Size: 4, Mtime: time.Unix(1700000000, 0)}}, []string{"/m"}); err != nil {
		t.Fatal(err)
	}
	files, _, err := d.ListDir("/m")
	if err != nil || len(files) != 3 || files[2].Name != "c.bin" || files[2].Hashed || !files[0].Hashed || files[2].Size != 4 {
		t.Fatalf("ListDir = %+v, %v", files, err)
	}
	entries, err := d.FilesUnder("/m", false)
	if err != nil || len(entries) != 3 || entries[2].Hashed || entries[2].Content != "" {
		t.Fatalf("FilesUnder = %+v, %v", entries, err)
	}
	groups, err := d.Duplicates(nil, false)
	if err != nil || len(groups) != 1 || len(groups[0].Locations) != 2 {
		t.Fatalf("Duplicates = %+v, %v", groups, err)
	}
	if n, err := d.CountUnhashed("/m", false); err != nil || n != 1 {
		t.Errorf("CountUnhashed = %d, %v", n, err)
	}
	if rm, err := d.RemoveInstance("/m/c.bin"); err != nil || rm.Instances != 1 || rm.Files != 0 {
		t.Errorf("RemoveInstance = %+v, %v", rm, err)
	}
	// the orphan sweep must not choke on NULL file_ids
	if _, err := d.CommitDiscovered([]db.DiscoveredFile{{Dir: "/m", Name: "d.bin", Size: 1, Mtime: time.Unix(1700000000, 0)}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec("DELETE FROM instance WHERE filename IN ('a.bin', 'b.bin')"); err != nil {
		t.Fatal(err)
	}
	if n, err := d.DeleteOrphanedFiles(); err != nil || n != 1 {
		t.Errorf("DeleteOrphanedFiles = %d, %v", n, err)
	}
}

// addFast records a fast-hashed instance under dir.
func addFast(t *testing.T, d *db.DB, dir, name string, size int64, head string) {
	t.Helper()
	mtime := time.Unix(1700000000, 0)
	if _, err := d.CommitDiscovered([]db.DiscoveredFile{{Dir: dir, Name: name, Size: size, Mtime: mtime}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := d.CommitScanBatch([]db.ScannedFile{{Dir: dir, Name: name, Size: size, Mtime: mtime, Sample: head}}); err != nil {
		t.Fatal(err)
	}
}

func TestMigrateV8(t *testing.T) {
	d := indextest.New(t)
	dbaccess.Exec(t, d, dbaccess.FileTagsV10, "DROP INDEX idx_instance_fast", "ALTER TABLE instance DROP COLUMN sha256_8kb", "DELETE FROM schema_version", "INSERT INTO schema_version (version) VALUES (8)")
	if err := d.RequireSchema(); err != db.ErrOutdatedSchema {
		t.Errorf("RequireSchema on v8: %v", err)
	}
	var out strings.Builder
	if err := d.Upgrade(&out); err != nil || !strings.Contains(out.String(), "schema v9") {
		t.Fatalf("Upgrade: %v, %q", err, out.String())
	}
	if err := d.RequireSchema(); err != nil {
		t.Error(err)
	}
	addFast(t, d, "/m", "a", 9000, "h")
	var n int
	if err := d.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE name = 'idx_instance_fast'").Scan(&n); err != nil || n != 1 {
		t.Errorf("index after migration: %d, %v", n, err)
	}
}

func TestFastHashLifecycle(t *testing.T) {
	d := indextest.New(t)
	addFast(t, d, "/m", "a", 9000, "h")
	files, err := d.DirFiles("/m")
	if r := files["a"]; err != nil || r.Hashed || !r.Sampled {
		t.Fatalf("DirFiles = %+v, %v", files, err)
	}
	if n, err := d.CountUnhashed("/m", true); err != nil || n != 0 {
		t.Errorf("CountUnhashed skipping fast = %d, %v", n, err)
	}
	if n, err := d.CountUnhashed("/m", false); err != nil || n != 1 {
		t.Errorf("CountUnhashed = %d, %v", n, err)
	}
	// a changed file loses its fast hash
	if _, err := d.CommitDiscovered([]db.DiscoveredFile{{Dir: "/m", Name: "a", Size: 9001, Mtime: time.Unix(1700000001, 0)}}, nil); err != nil {
		t.Fatal(err)
	}
	if files, _ := d.DirFiles("/m"); files["a"].Sampled {
		t.Error("fast hash survived a change")
	}
	// a full hash replaces it, and a late fast hash can't come back beside it
	addFast(t, d, "/m", "a", 9000, "h")
	full := db.ScannedFile{Dir: "/m", Name: "a", Size: 9000, Mtime: time.Unix(1700000000, 0), MD5: "m", SHA256: "s", Sample: "h"}
	if _, err := d.CommitScanBatch([]db.ScannedFile{full}); err != nil {
		t.Fatal(err)
	}
	full.MD5, full.SHA256 = "", ""
	if _, err := d.CommitScanBatch([]db.ScannedFile{full}); err != nil {
		t.Fatal(err)
	}
	if files, _ := d.DirFiles("/m"); !files["a"].Hashed || files["a"].Sampled {
		t.Errorf("after full hash: %+v", files["a"])
	}
}

func TestPotentialDuplicates(t *testing.T) {
	d := indextest.New(t)
	if groups, err := d.PotentialDuplicates(nil, false); err != nil || len(groups) != 0 {
		t.Fatalf("empty: %+v, %v", groups, err)
	}
	head := func(content string) string { // what indextest.AddFile stores in file.sha256_sample
		var h string
		if err := d.QueryRow("SELECT sha256_sample FROM file WHERE filesize = ?", len(content)).Scan(&h); err != nil {
			t.Fatal(err)
		}
		return h
	}
	indextest.AddFile(t, d, "/h/hashed1", "aaaa")
	indextest.AddFile(t, d, "/h/hashed2", "aaaa") // hashed+hashed alone: confirmed, not potential
	indextest.AddFile(t, d, "/h/other", "bbbbbb")
	addFast(t, d, "/q", "matches-other", 6, head("bbbbbb")) // fast+hashed
	addFast(t, d, "/q", "q1", 9000, "h1")                   // fast+fast
	addFast(t, d, "/q/sub", "q2", 9000, "h1")
	addFast(t, d, "/q", "other-size", 9001, "h1") // same head, other size
	addFast(t, d, "/q", "other-head", 9000, "h2") // same size, other head
	if _, err := d.CommitDiscovered([]db.DiscoveredFile{{Dir: "/q", Name: "unhashed", Size: 9000, Mtime: time.Unix(1700000000, 0)}}, nil); err != nil {
		t.Fatal(err)
	}

	groups, err := d.PotentialDuplicates(nil, false)
	if err != nil || len(groups) != 2 {
		t.Fatalf("PotentialDuplicates = %+v, %v", groups, err)
	}
	if g := groups[0]; !slices.Equal(g.Locations, []string{"/q/q1", "/q/sub/q2"}) || len(g.Unverified) != 2 || g.Wasted != 9000 {
		t.Errorf("fast+fast = %+v", g)
	}
	if g := groups[1]; !slices.Equal(g.Locations, []string{"/h/other", "/q/matches-other"}) || !slices.Equal(g.Unverified, []string{"/q/matches-other"}) {
		t.Errorf("fast+hashed = %+v", g)
	}

	subTree := []string{"/q/sub"}
	if groups, err := d.PotentialDuplicates(subTree, false); err != nil || len(groups) != 1 || len(groups[0].Locations) != 2 {
		t.Errorf("filter = %+v, %v", groups, err)
	}
	if groups, err := d.PotentialDuplicates(subTree, true); err != nil || len(groups) != 0 {
		t.Errorf("within = %+v, %v", groups, err)
	}

	if fast, none, err := d.CountNotFullyHashed(nil, 0); err != nil || fast != 5 || none != 1 {
		t.Errorf("CountNotFullyHashed = %d, %d, %v", fast, none, err)
	}
	if fast, none, err := d.CountNotFullyHashed(subTree, 0); err != nil || fast != 1 || none != 0 {
		t.Errorf("CountNotFullyHashed in sub = %d, %d, %v", fast, none, err)
	}
	if fast, none, err := d.CountNotFullyHashed(nil, 9001); err != nil || fast != 1 || none != 0 {
		t.Errorf("CountNotFullyHashed min size = %d, %d, %v", fast, none, err)
	}
}

func TestDuplicatesContentKeys(t *testing.T) {
	d := indextest.New(t)
	mtime := time.Unix(1700000000, 0)
	add := func(name, sha string, noexif *string) {
		t.Helper()
		f := db.ScannedFile{Dir: "/m", Name: name, Size: 10, Mtime: mtime, MD5: "md5" + sha, SHA256: sha, Sample: "h", NoExifJPEG: noexif}
		if res, err := d.CommitScanBatch([]db.ScannedFile{f}); err != nil || len(res.Failed) > 0 {
			t.Fatalf("%s: %+v, %v", name, res, err)
		}
	}
	stripped, shared, orphaned := "stripped", "shared", "orphaned"
	add("photo.jpg", "with-exif", &stripped) // the same picture stored stripped under a non-JPEG name
	add("photo.bin", "stripped", nil)
	add("a.jpg", "a", &shared) // same no-EXIF hash, one instance each
	add("b.jpg", "b", &shared)
	add("c.bin", "c", nil) // one File, two instances
	add("c-copy.bin", "c", nil)
	add("unique.bin", "unique", nil)
	add("gone.jpg", "gone", &orphaned) // shares a no-EXIF hash with a file row that lost its instance
	add("kept.jpg", "kept", &orphaned)
	if _, err := d.Exec("DELETE FROM instance WHERE filename = 'gone.jpg'"); err != nil {
		t.Fatal(err)
	}

	groups, err := d.Duplicates(nil, false)
	if err != nil {
		t.Fatal(err)
	}
	var got [][]string
	for _, g := range groups {
		got = append(got, g.Locations)
	}
	slices.SortFunc(got, slices.Compare)
	want := [][]string{{"/m/a.jpg", "/m/b.jpg"}, {"/m/c-copy.bin", "/m/c.bin"}, {"/m/photo.bin", "/m/photo.jpg"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Duplicates = %v, want %v", got, want)
	}
}

// Duplicates must agree with grouping every instance by its content key.
func TestDuplicatesMatchesContentGrouping(t *testing.T) {
	d := indextest.New(t)
	r := rand.New(rand.NewPCG(1, 2))
	mtime := time.Unix(1700000000, 0)
	var batch []db.ScannedFile
	for i := range 500 {
		sha := fmt.Sprintf("s%d", r.IntN(350)) // some files share content
		name := fmt.Sprintf("f%d.bin", i)
		var noexif *string
		switch n := r.IntN(10); {
		case n < 3: // a JPEG, which may share its no-EXIF hash
			x := fmt.Sprintf("x%d", r.IntN(60))
			noexif, name = &x, fmt.Sprintf("f%d.jpg", i)
		case n == 3: // a stripped JPEG's content under a non-JPEG name
			sha = fmt.Sprintf("x%d", r.IntN(60))
		}
		batch = append(batch, db.ScannedFile{Dir: fmt.Sprintf("/m/d%d", i%7), Name: name, Size: int64(r.IntN(5) + 1), Mtime: mtime,
			MD5: "md5" + sha, SHA256: sha, Sample: "h", NoExifJPEG: noexif})
	}
	if res, err := d.CommitScanBatch(batch); err != nil || len(res.Failed) > 0 {
		t.Fatalf("%+v, %v", res, err)
	}
	if _, err := d.Exec("DELETE FROM instance WHERE id % 9 = 0"); err != nil { // leaves some file rows orphaned
		t.Fatal(err)
	}

	rows, err := d.Query(`SELECT COALESCE(f.sha256_noexif_jpeg, f.sha256), i.dir_id, i.filename
FROM file f JOIN instance i ON i.file_id = f.id WHERE f.filesize > 0`)
	if err != nil {
		t.Fatal(err)
	}
	dirs := map[int64]string{}
	byKey := map[string][]string{}
	for rows.Next() {
		var key, name string
		var dir int64
		if err := rows.Scan(&key, &dir, &name); err != nil {
			t.Fatal(err)
		}
		byKey[key] = append(byKey[key], fmt.Sprintf("%d/%s", dir, name))
		dirs[dir] = ""
	}
	rows.Close()
	for id := range dirs {
		var name string
		if err := d.QueryRow("SELECT name FROM dir WHERE id = ?", id).Scan(&name); err != nil {
			t.Fatal(err)
		}
		dirs[id] = "/m/" + name + "/"
	}
	var want [][]string
	for _, insts := range byKey {
		if len(insts) < 2 {
			continue
		}
		var paths []string
		for _, in := range insts {
			var id int64
			var name string
			if _, err := fmt.Sscanf(in, "%d/%s", &id, &name); err != nil {
				t.Fatal(err)
			}
			paths = append(paths, dirs[id]+name)
		}
		slices.Sort(paths)
		want = append(want, paths)
	}
	slices.SortFunc(want, slices.Compare)
	if len(want) == 0 {
		t.Fatal("test data has no duplicates")
	}

	groups, err := d.Duplicates(nil, false)
	if err != nil {
		t.Fatal(err)
	}
	var got [][]string
	for _, g := range groups {
		got = append(got, g.Locations)
	}
	slices.SortFunc(got, slices.Compare)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Duplicates = %v\nwant %v", got, want)
	}
}

// A filtered Duplicates must equal the whole-index groups kept by the same rule.
func TestDuplicatesFilteredMatchesWholeIndex(t *testing.T) {
	d := indextest.New(t)
	mtime := time.Unix(1700000000, 0)
	var batch []db.ScannedFile
	add := func(dir, name, sha string, size int64, noexif string) {
		f := db.ScannedFile{Dir: dir, Name: name, Size: size, Mtime: mtime, MD5: "md5" + sha, SHA256: sha, Sample: "h"}
		if noexif != "" {
			f.NoExifJPEG = &noexif
		}
		batch = append(batch, f)
	}
	add("/m/in", "river.jpg", "with-exif", 10, "stripped1") // stripped JPEG under a non-JPEG name, outside
	add("/m/out", "cloud.bin", "stripped1", 10, "")
	add("/m/in/sub", "apple.bin", "inside", 10, "") // a group fully inside
	add("/m/in/sub", "pear.bin", "inside", 10, "")
	add("/m/in", "lemon.bin", "span", 10, "") // a group spanning in and out
	add("/m/out", "grape.bin", "span", 10, "")
	add("/m/out", "stone.bin", "outside", 10, "") // a group fully outside
	add("/m/out", "brick.bin", "outside", 10, "")
	add("/m/in", "empty.bin", "zero", 0, "") // zero-size files never group
	add("/m/in", "void.bin", "zero", 0, "")
	add("/m/in2", "forest.jpg", "with-exif2", 10, "stripped2") // cross-key pair fully inside
	add("/m/in2", "moss.bin", "stripped2", 10, "")
	add("/m/in2", "ocean.bin", "stripped3", 10, "") // non-JPEG name inside, its JPEG outside
	add("/m/out", "wave.jpg", "with-exif3", 10, "stripped3")
	if res, err := d.CommitScanBatch(batch); err != nil || len(res.Failed) > 0 {
		t.Fatalf("%+v, %v", res, err)
	}
	all, err := d.Duplicates(nil, false)
	if err != nil || len(all) == 0 {
		t.Fatalf("Duplicates(nil) = %+v, %v", all, err)
	}
	locations := func(groups []db.DupGroup) [][]string {
		var out [][]string
		for _, g := range groups {
			out = append(out, g.Locations)
		}
		slices.SortFunc(out, slices.Compare)
		return out
	}
	for _, sub := range []string{"/m/in", "/m/in/sub", "/m/in2", "/m/out", "/m"} {
		if ok, err := d.IsDir(sub); err != nil || !ok {
			t.Fatalf("IsDir(%s) = %v, %v", sub, ok, err)
		}
		for _, within := range []bool{false, true} {
			var want []db.DupGroup
			for _, g := range all {
				n := 0
				for _, p := range g.Locations {
					if p == sub || strings.HasPrefix(p, sub+"/") {
						n++
					}
				}
				if n > 0 && (!within || n == len(g.Locations)) {
					want = append(want, g)
				}
			}
			got, err := d.Duplicates([]string{sub}, within)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(locations(got), locations(want)) {
				t.Errorf("Duplicates(%s, within=%v) = %v, want %v", sub, within, locations(got), locations(want))
			}
		}
	}
	for _, scope := range [][]string{{}, {"/m/absent"}} { // a scope that holds no dir has no groups
		if groups, err := d.Duplicates(scope, false); err != nil || len(groups) != 0 {
			t.Errorf("Duplicates(%q) = %+v, %v", scope, groups, err)
		}
	}
	if whole, err := d.Duplicates([]string{"/"}, false); err != nil || len(whole) != len(all) {
		t.Errorf(`Duplicates("/") = %d groups, %v; want the whole index's %d`, len(whole), err, len(all))
	}
}

func TestDirListerReusesAndRefreshes(t *testing.T) {
	d := indextest.New(t)
	indextest.AddFile(t, d, "/a/b/c/one", "1")
	indextest.AddFile(t, d, "/a/b/d/two", "2")
	indextest.AddFile(t, d, "/x/three", "3")
	l, err := d.NewDirLister()
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	has := func(dir, name string) bool {
		t.Helper()
		files, err := l.Files(dir)
		if err != nil {
			t.Fatal(err)
		}
		_, ok := files[name]
		return ok
	}
	for _, c := range []struct {
		dir, name string
		want      bool
	}{
		{"/a/b/c", "one", true}, {"/a/b/d", "two", true}, {"/a/b/d", "one", false},
		{"/x", "three", true}, {"/a/b/c", "one", true},
		{"/a/new/deep", "four", false}, {"/a/b", "one", false}, {"", "one", false},
	} {
		if got := has(c.dir, c.name); got != c.want {
			t.Errorf("Files(%q)[%q] = %v, want %v", c.dir, c.name, got, c.want)
		}
	}
	// A dir that was missing is found once it exists: misses aren't remembered.
	indextest.AddFile(t, d, "/a/new/deep/four", "4")
	if !has("/a/new/deep", "four") {
		t.Error("dir created after a miss not found")
	}
}

func TestUnhashedPages(t *testing.T) {
	d := indextest.New(t)
	var want []string
	var files []db.DiscoveredFile
	for i := range 25 {
		dir := "/out"
		if i%5 != 0 { // scope files are spread across pages of outsiders and two dirs
			dir = fmt.Sprintf("/m/sub%d", i%2)
			want = append(want, fmt.Sprintf("%s/f%d", dir, i))
		}
		files = append(files, db.DiscoveredFile{Dir: dir, Name: fmt.Sprintf("f%d", i), Size: 1, Mtime: time.Unix(1700000000, 0)})
	}
	if _, err := d.CommitDiscovered(files, nil); err != nil {
		t.Fatal(err)
	}
	pages, err := d.UnhashedPages("/m", false)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for {
		page, err := pages.Next(3)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		if len(page) > 3 {
			t.Fatalf("page of %d", len(page))
		}
		for _, u := range page {
			got = append(got, u.Path)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}

	// A page wholly outside the scope must not end the paging early.
	pages, err = d.UnhashedPages("/m/sub1", false)
	if err != nil {
		t.Fatal(err)
	}
	if page, err := pages.Next(1); err != nil || len(page) != 1 || page[0].Path != "/m/sub1/f1" {
		t.Fatalf("first page %v, %v", page, err)
	}

	// An indexed file is its own scope; an unknown path has none.
	pages, err = d.UnhashedPages("/out/f5", false)
	if err != nil {
		t.Fatal(err)
	}
	if page, err := pages.Next(10); err != nil || len(page) != 1 || page[0].Path != "/out/f5" {
		t.Fatalf("file scope %v, %v", page, err)
	}
	if pages, err = d.UnhashedPages("/nowhere/x", false); err != nil || pages != nil {
		t.Fatalf("unknown path: %v, %v", pages, err)
	}
}

// A tree with more dirs or files than SQLite takes bound variables (32766) must still go.
func TestRemoveHugeTree(t *testing.T) {
	const dirs, files = 40000, 40000
	d := indextest.New(t)
	indextest.AddFile(t, d, "/keep/k", "k")
	indextest.AddFile(t, d, "/big/a/f", "f")
	id, _, err := db.DirByPath(d, "/big/a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM s WHERE i < ?)
INSERT INTO dir (parent_id, name, name_lower) SELECT ?, 'd' || i, 'd' || i FROM s`, dirs, *id); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM s WHERE i < ?)
INSERT INTO file (md5, sha256, filesize) SELECT 'big' || i, 'big' || i, 1 FROM s`, files); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO instance (file_id, dir_id, filename, filename_lower, size)
SELECT id, ?, md5, md5, 1 FROM file WHERE md5 LIKE 'big%'`, *id); err != nil {
		t.Fatal(err)
	}
	r, err := d.RemoveTree("/big/a")
	if err != nil {
		t.Fatal(err)
	}
	if r.Instances != files+1 || r.Files != files+1 || r.Dirs != dirs+2 { // the subdirs, /big/a, and /big left empty
		t.Errorf("RemoveTree = %+v", r)
	}
	if files, err := d.DirFiles("/keep"); err != nil || len(files) != 1 {
		t.Errorf("/keep = %v, %v", files, err)
	}
}

// RemoveTree deletes the file rows only this tree used, and no others.
func TestRemoveTreeOrphans(t *testing.T) {
	d := indextest.New(t)
	indextest.AddFile(t, d, "/m/tree/only", "only")
	indextest.AddFile(t, d, "/m/tree/twice", "twice")
	indextest.AddFile(t, d, "/m/tree/sub/twice", "twice")
	indextest.AddFile(t, d, "/m/tree/shared", "shared")
	indextest.AddFile(t, d, "/m/keep/shared", "shared")
	if _, err := d.CommitDiscovered([]db.DiscoveredFile{{Dir: "/m/tree", Name: "unhashed", Size: 1, Mtime: time.Unix(1700000000, 0)}}, nil); err != nil {
		t.Fatal(err)
	}
	unrelated := indextest.AddFile(t, d, "/m/keep/orphan", "orphan")
	if _, err := d.Exec("DELETE FROM instance WHERE id = ?", unrelated); err != nil {
		t.Fatal(err)
	}

	r, err := d.RemoveTree("/m/tree")
	if err != nil || r != (db.RemovedTree{Instances: 5, Files: 2, Dirs: 2}) {
		t.Fatalf("RemoveTree = %+v, %v", r, err)
	}
	if files, err := d.DirFiles("/m/keep"); err != nil || !files["shared"].Hashed {
		t.Errorf("/m/keep lost its hash: %v, %v", files, err)
	}
	// the earlier orphan is still there, for the next scan's sweep
	if n, err := d.DeleteOrphanedFiles(); err != nil || n != 1 {
		t.Errorf("DeleteOrphanedFiles = %d, %v", n, err)
	}
}

func TestRemoveTreeNoInstances(t *testing.T) {
	d := indextest.New(t)
	indextest.AddFile(t, d, "/m/x", "x")
	if err := d.RecordDirs([]string{"/m/a/b"}); err != nil {
		t.Fatal(err)
	}
	r, err := d.RemoveTree("/m/a/b")
	if err != nil || r != (db.RemovedTree{Dirs: 2}) { // b, and a left empty
		t.Fatalf("RemoveTree = %+v, %v", r, err)
	}
	if _, found, _ := db.DirByPath(d, "/m"); !found {
		t.Error("/m still holds a file but was removed")
	}
}

// Listings build the same paths lazily and from the whole dir table.
func TestListingsPreloadedPaths(t *testing.T) {
	d := indextest.New(t)
	indextest.AddFile(t, d, "/m/a/report.txt", "1")
	indextest.AddFile(t, d, "/m/b/c/report.txt", "2")
	list := func() []string {
		t.Helper()
		var out []string
		found, err := d.FindByName("*report*", "/m", true, true)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range found {
			out = append(out, f.Path)
		}
		entries, err := d.FilesUnder("/m", true)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			out = append(out, e.Path)
		}
		return out
	}
	lazy := list()
	if want := []string{"/m/a/report.txt", "/m/b/c/report.txt", "/m/a/report.txt", "/m/b/c/report.txt"}; !slices.Equal(lazy, want) {
		t.Fatalf("lazy = %v", lazy)
	}
	defer db.SetPreloadDirs(1)()
	if got := list(); !slices.Equal(got, lazy) {
		t.Errorf("preloaded = %v, lazy = %v", got, lazy)
	}
}

func indexNames(t *testing.T, d *db.DB) []string {
	t.Helper()
	rows, err := d.Query("SELECT name FROM sqlite_master WHERE type = 'index' AND name LIKE 'idx_%' ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

// An upgraded v9 DB ends up with the same indexes as a new one, and keeps its data.
func TestUpgradeV9DropsRedundantIndexes(t *testing.T) {
	d := indextest.New(t)
	fresh := indexNames(t, d)
	indextest.AddFile(t, d, "/m/a.txt", "a")
	for _, q := range []string{
		dbaccess.FileTagsV10,
		"CREATE INDEX idx_instance_dir_id ON instance(dir_id)",
		"CREATE INDEX idx_instance_filename ON instance(filename)",
		"CREATE INDEX idx_instance_filename_lower ON instance(filename_lower)",
		"CREATE INDEX idx_instance_mtime ON instance(mtime)",
		"CREATE INDEX idx_file_md5 ON file(md5)",
		"CREATE INDEX idx_dir_parent_id ON dir(parent_id)",
		"CREATE INDEX idx_dir_name ON dir(name)",
		"CREATE INDEX idx_dir_name_lower ON dir(name_lower)",
		"CREATE INDEX idx_tag_name ON tag(name)",
		"CREATE INDEX idx_file_tag_tag_id ON file_tag(tag_id)",
		"CREATE INDEX idx_dir_tag_tag_id ON dir_tag(tag_id)",
		"DELETE FROM schema_version", "INSERT INTO schema_version (version) VALUES (9)",
	} {
		if _, err := d.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	if err := d.RequireSchema(); err != db.ErrOutdatedSchema {
		t.Fatalf("RequireSchema = %v", err)
	}
	var out strings.Builder
	if err := d.Upgrade(&out); err != nil || !strings.Contains(out.String(), "schema v10") {
		t.Fatalf("Upgrade: %v, %q", err, out.String())
	}
	if err := d.RequireSchema(); err != nil {
		t.Fatal(err)
	}
	if got := indexNames(t, d); !slices.Equal(got, fresh) {
		t.Errorf("indexes = %v, want %v", got, fresh)
	}
	if files, err := d.DirFiles("/m"); err != nil || len(files) != 1 {
		t.Errorf("DirFiles = %v, %v", files, err)
	}
}

// A v10 DB's file tags move to content; what has no content yet stays pending, and a
// tag on an empty file goes, its path printed.
func TestMigrateV10(t *testing.T) {
	d := indextest.New(t)
	tagged := indextest.AddFile(t, d, "/m/tagged.txt", "harbor")
	indextest.AddFile(t, d, "/m/copy.txt", "harbor")
	alone := indextest.AddFile(t, d, "/m/alone.txt", "meadow")
	unhashed := indextest.AddFile(t, d, "/m/unhashed.txt", "clover")
	empty := indextest.AddFile(t, d, "/m/empty", "")
	emptyUnhashed := indextest.AddFile(t, d, "/m/empty-unhashed", "")
	dir, _, _ := db.DirByPath(d, "/m")
	stmts := []string{dbaccess.FileTagsV10,
		"DELETE FROM schema_version", "INSERT INTO schema_version (version) VALUES (10)",
		"INSERT INTO tag (id, name) VALUES (1, 'amber'), (2, 'velvet')",
		fmt.Sprintf("UPDATE instance SET file_id = NULL WHERE id IN (%d, %d)", unhashed, emptyUnhashed),
		fmt.Sprintf("INSERT INTO file_tag (tag_id, instance_id) VALUES (1, %d), (2, %d), (1, %d), (1, %d), (1, %d), (2, %d)",
			tagged, tagged, alone, unhashed, empty, emptyUnhashed),
		fmt.Sprintf("INSERT INTO dir_tag (tag_id, dir_id) VALUES (2, %d)", *dir),
	}
	for _, q := range stmts {
		if _, err := d.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	var out strings.Builder
	if err := d.Upgrade(&out); err != nil {
		t.Fatal(err)
	}
	if err := d.RequireSchema(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Dropping tag #amber from empty file: /m/empty\n",
		"Dropping tag #velvet from empty file: /m/empty-unhashed\n",
		"2 copies gained a tag", // copy.txt, once per tag of tagged.txt
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q: %q", want, out.String())
		}
	}
	if strings.Contains(out.String(), "schema v10") {
		t.Errorf("a v10 DB ran the v10 step: %q", out.String())
	}
	for path, want := range map[string]string{
		"tagged.txt":   "amber velvet",
		"copy.txt":     "amber velvet",
		"alone.txt":    "amber",
		"unhashed.txt": "amber",
	} {
		tags, err := d.EntryTags("/m", []string{path})
		if err != nil || strings.Join(tags[path], " ") != want {
			t.Errorf("%s: tags %v, %v, want %s", path, tags[path], err, want)
		}
	}
	for _, name := range []string{"empty", "empty-unhashed"} {
		if tags, err := d.EntryTags("/m", []string{name}); err != nil || len(tags) != 0 {
			t.Errorf("%s: tags %v, %v", name, tags, err)
		}
	}
	var pending, gone, table int
	d.QueryRow("SELECT COUNT(*) FROM pending_tag").Scan(&pending)
	d.QueryRow("SELECT COUNT(*) FROM content_tag WHERE gone_at IS NOT NULL").Scan(&gone)
	d.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE name IN ('file_tag', 'idx_file_tag_instance_id')").Scan(&table)
	if pending != 1 || gone != 0 || table != 0 {
		t.Errorf("pending = %d, gone = %d, old objects left = %d", pending, gone, table)
	}
	// dir tags are left as they were
	if subdirs, err := d.EntryTags("/", []string{"m"}); err != nil || strings.Join(subdirs["m"], " ") != "velvet" {
		t.Errorf("dir tags %v, %v", subdirs, err)
	}
	// an upgraded DB ends up with the same objects as a new one
	if got, want := schemaObjects(t, d), schemaObjects(t, indextest.New(t)); !slices.Equal(got, want) {
		t.Errorf("objects:\n got %v\nwant %v", got, want)
	}
}

func schemaObjects(t *testing.T, d *db.DB) []string {
	t.Helper()
	rows, err := d.Query("SELECT type || ' ' || name FROM sqlite_master ORDER BY 1")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

// RemoveInstance is API only (paras-commander's delete); the CLI removes dir trees.
func TestRemoveInstanceKeepsContentTag(t *testing.T) {
	d := indextest.New(t)
	id := indextest.AddFile(t, d, "/m/a.txt", "harbor")
	if _, err := d.AddTags(db.TagTarget{Instances: []int64{id}}, []string{"amber"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.RemoveInstance("/m/a.txt"); err != nil {
		t.Fatal(err)
	}
	var gone int
	if err := d.QueryRow("SELECT COUNT(*) FROM content_tag WHERE gone_at IS NOT NULL").Scan(&gone); err != nil || gone != 1 {
		t.Errorf("rows with gone_at = %d, %v", gone, err)
	}
	sha := sha256.Sum256([]byte("harbor"))
	sum := hex.EncodeToString(sha[:])
	if _, err := d.CommitScanBatch([]db.ScannedFile{{Dir: "/n", Name: "b.txt", Size: 6, Mtime: time.Unix(1700000000, 0), MD5: sum[:32], SHA256: sum}}); err != nil {
		t.Fatal(err)
	}
	if tags, err := d.EntryTags("/n", []string{"b.txt"}); err != nil || len(tags["b.txt"]) != 1 {
		t.Errorf("tags where the content came back = %v, %v", tags, err)
	}
	if err := d.QueryRow("SELECT COUNT(*) FROM content_tag WHERE gone_at IS NOT NULL").Scan(&gone); err != nil || gone != 0 {
		t.Errorf("rows with gone_at after it came back = %d, %v", gone, err)
	}
}

// A v11 DB's first-8-KB hashes are not samples: the columns take the sample name
// and lose every value, and sample_tag appears.
func TestMigrateV11(t *testing.T) {
	d := indextest.New(t)
	indextest.AddFile(t, d, "/m/harbor.txt", "harbor")
	addFast(t, d, "/m", "meadow", 9000, "h")
	dbaccess.Exec(t, d, dbaccess.SampleV11)
	if err := d.RequireSchema(); err != db.ErrOutdatedSchema {
		t.Fatalf("RequireSchema = %v", err)
	}
	var out strings.Builder
	if err := d.Upgrade(&out); err != nil || !strings.Contains(out.String(), "schema v12") || strings.Contains(out.String(), "schema v11") {
		t.Fatalf("Upgrade: %v, %q", err, out.String())
	}
	if err := d.RequireSchema(); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := d.QueryRow(`SELECT (SELECT COUNT(sha256_sample) FROM file) + (SELECT COUNT(sha256_sample) FROM instance)
+ (SELECT COUNT(*) FROM sample_tag)`).Scan(&left); err != nil || left != 0 {
		t.Errorf("samples left = %d, %v", left, err)
	}
	fresh := indextest.New(t)
	if got, want := indexNames(t, d), indexNames(t, fresh); !slices.Equal(got, want) {
		t.Errorf("indexes = %v, want %v", got, want)
	}
}

func TestUnsampledInstances(t *testing.T) {
	d := indextest.New(t)
	hashed := indextest.AddFile(t, d, "/m/harbor.txt", "harbor")
	addFast(t, d, "/m", "sampled", 30000, "h")
	if _, err := d.CommitDiscovered([]db.DiscoveredFile{
		{Dir: "/m", Name: "bare", Size: 30000, Mtime: time.Unix(1700000000, 0)},
		{Dir: "/m", Name: "empty", Size: 0, Mtime: time.Unix(1700000000, 0)},
	}, nil); err != nil {
		t.Fatal(err)
	}
	target, err := d.TreeTarget("/m")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := d.UnsampledInstances(target); err != nil || n != 1 {
		t.Errorf("UnsampledInstances = %d, %v; want only bare", n, err)
	}
	if n, err := d.UnsampledInstances(db.TagTarget{Instances: []int64{hashed}}); err != nil || n != 0 {
		t.Errorf("hashed: %d, %v", n, err)
	}
}

// A v12 DB gains the directory print tables.
func TestMigrateV12(t *testing.T) {
	d := indextest.New(t)
	indextest.AddFile(t, d, "/m/harbor.txt", "harbor")
	dbaccess.Exec(t, d, dbaccess.PrintV12)
	var out strings.Builder
	if err := d.Upgrade(&out); err != nil || !strings.Contains(out.String(), "schema v13") || !strings.Contains(out.String(), "schema v14") || strings.Contains(out.String(), "schema v12") {
		t.Fatalf("Upgrade: %v, %q", err, out.String())
	}
	if err := d.RequireSchema(); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"dir_print", "dir_print_tag", "dir_print_entry"} {
		if ok, err := dbHasTable(d, table); err != nil || !ok {
			t.Errorf("%s: %v, %v", table, ok, err)
		}
	}
}

// A v15 DB gains the sampled counts, counted from its instances.
func TestMigrateV15(t *testing.T) {
	d := indextest.New(t)
	indextest.AddFile(t, d, "/m/a/harbor.txt", "harbor")
	addFast(t, d, "/m/a/b", "meadow", 30000, "h")
	indextest.AddUnhashed(t, d, "/m/c/orchard", 3)
	dbaccess.Exec(t, d, dbaccess.SampledV15)
	if err := d.RequireSchema(); err != db.ErrOutdatedSchema {
		t.Fatalf("RequireSchema = %v", err)
	}
	var out strings.Builder
	if err := d.Upgrade(&out); err != nil || !strings.Contains(out.String(), "schema v16") || strings.Contains(out.String(), "schema v15") {
		t.Fatalf("Upgrade: %v, %q", err, out.String())
	}
	if err := d.RequireSchema(); err != nil {
		t.Fatal(err)
	}
	checkUnhashed(t, d)
}

// A v13 DB gains the unhashed counts, counted from its instances.
func TestMigrateV13(t *testing.T) {
	d := indextest.New(t)
	indextest.AddFile(t, d, "/m/a/harbor.txt", "harbor")
	if _, err := d.CommitDiscovered([]db.DiscoveredFile{
		{Dir: "/m/a/b", Name: "meadow", Size: 3, Mtime: time.Unix(1700000000, 0)},
		{Dir: "/m/c", Name: "orchard", Size: 3, Mtime: time.Unix(1700000000, 0)},
		{Dir: "/m/c", Name: "lantern", Size: 3, Mtime: time.Unix(1700000000, 0)},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := d.CommitScanBatch([]db.ScannedFile{{Dir: "/m/c", Name: "lantern", Size: 3, Mtime: time.Unix(1700000000, 0), Sample: "h"}}); err != nil {
		t.Fatal(err)
	}
	dbaccess.Exec(t, d, dbaccess.UnhashedV13)
	if err := d.RequireSchema(); err != db.ErrOutdatedSchema {
		t.Fatalf("RequireSchema = %v", err)
	}
	var out strings.Builder
	if err := d.Upgrade(&out); err != nil || !strings.Contains(out.String(), "schema v14") || strings.Contains(out.String(), "schema v13") {
		t.Fatalf("Upgrade: %v, %q", err, out.String())
	}
	if err := d.RequireSchema(); err != nil {
		t.Fatal(err)
	}
	checkUnhashed(t, d)
	if got := unhashedOf(t, d, "/m"); got != 3 {
		t.Errorf("unhashed under /m = %d, want 3", got)
	}
}

func dbHasTable(d *db.DB, name string) (bool, error) {
	var n int
	err := d.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?", name).Scan(&n)
	return n > 0, err
}

// A write transaction that reads before it writes waits for another writer's commit
// instead of failing with "database is locked" on a stale snapshot.
func TestBeginWaitsForConcurrentWriter(t *testing.T) {
	d := indextest.New(t)
	scan, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scan.Exec("INSERT INTO dir (parent_id, name, name_lower) VALUES (NULL, 'harbor', 'harbor')"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error)
	go func() {
		tx, err := d.Begin()
		if err != nil {
			done <- err
			return
		}
		defer tx.Rollback()
		var n int
		if err := tx.QueryRow("SELECT COUNT(*) FROM dir").Scan(&n); err != nil {
			done <- err
			return
		}
		if _, err := tx.Exec("INSERT INTO dir (parent_id, name, name_lower) VALUES (NULL, 'lantern', 'lantern')"); err != nil {
			done <- err
			return
		}
		done <- tx.Commit()
	}()
	time.Sleep(100 * time.Millisecond)
	if err := scan.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
