package db_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/paranoidi/fileindex/db"
	"github.com/paranoidi/fileindex/indextest"
	"github.com/paranoidi/fileindex/internal/dbaccess"
)

func TestIsDir(t *testing.T) {
	d := indextest.New(t)
	indextest.AddFile(t, d, "/m/a/x.txt", "x")
	for p, want := range map[string]bool{"/": true, "/m": true, "/m/a": true, "/m/a/x.txt": false, "/m/b": false, "": false, ".": false} {
		if got, err := d.IsDir(p); err != nil || got != want {
			t.Errorf("IsDir(%q) = %v, %v; want %v", p, got, err, want)
		}
	}
}

// The per-dir listings answer by entry name and give nothing for a dir the index lacks.
func TestDirListings(t *testing.T) {
	d := indextest.New(t)
	indextest.AddFile(t, d, "/m/one.txt", "same")
	indextest.AddFile(t, d, "/m/two.txt", "same")
	indextest.AddFile(t, d, "/m/solo.txt", "alone")
	indextest.AddFile(t, d, "/m/empty", "")
	indextest.AddFile(t, d, "/m/sub/deep/leaf.txt", "same")
	indextest.AddFile(t, d, "/m/sub/top.txt", "top")
	indextest.AddUnhashed(t, d, "/m/pending.txt", 5)
	indextest.AddUnhashed(t, d, "/m/sub/deep/waiting.txt", 5)

	if got, err := d.CopyCounts("/m"); err != nil || !reflect.DeepEqual(got, map[string]int{"one.txt": 3, "two.txt": 3, "solo.txt": 1, "empty": 0}) {
		t.Errorf("CopyCounts = %v, %v", got, err)
	}
	sum := func(s string) string {
		h := sha256.Sum256([]byte(s))
		return hex.EncodeToString(h[:])
	}
	if got, err := d.ContentKeys("/m"); err != nil || !reflect.DeepEqual(got, map[string]string{"one.txt": sum("same"), "two.txt": sum("same"), "solo.txt": sum("alone")}) {
		t.Errorf("ContentKeys = %v, %v", got, err)
	}
	if got, err := d.FileHashes("/m"); err != nil || len(got) != 4 || got["one.txt"] != sum("same") || got["empty"] != sum("") {
		t.Errorf("FileHashes = %v, %v", got, err)
	}
	if got, err := d.SubdirFileCounts("/m"); err != nil || !reflect.DeepEqual(got, map[string]int64{"sub": 3}) {
		t.Errorf("SubdirFileCounts = %v, %v", got, err)
	}
	subs, err := d.Subdirs("/m")
	if err != nil || !reflect.DeepEqual(subs, map[string]db.ListedDir{"sub": {Name: "sub", Unhashed: true, NoHash: true}}) {
		t.Errorf("Subdirs = %v, %v", subs, err)
	}
	if subs, err = d.Subdirs("/m/sub"); err != nil || subs["deep"].Unhashed != true {
		t.Errorf("Subdirs(sub) = %v, %v", subs, err)
	}
	seen, err := d.EntrySeen("/m")
	if err != nil || len(seen) != 6 {
		t.Fatalf("EntrySeen = %v, %v", seen, err)
	}
	if s := seen["one.txt"]; s.First.IsZero() || s.Last.IsZero() || s.First.Location() != time.UTC || time.Since(s.Last) > time.Hour || time.Since(s.Last) < -time.Minute {
		t.Errorf("EntrySeen[one.txt] = %+v, want recent UTC times", s)
	}
	if _, ok := seen["sub"]; !ok {
		t.Errorf("EntrySeen has no subdir: %v", seen)
	}
	for _, p := range []string{"/absent", "/m/one.txt"} {
		if got, err := d.CopyCounts(p); err != nil || len(got) != 0 {
			t.Errorf("CopyCounts(%q) = %v, %v; want none", p, got, err)
		}
		if got, err := d.EntrySeen(p); err != nil || len(got) != 0 {
			t.Errorf("EntrySeen(%q) = %v, %v; want none", p, got, err)
		}
		if got, err := d.Subdirs(p); err != nil || len(got) != 0 {
			t.Errorf("Subdirs(%q) = %v, %v; want none", p, got, err)
		}
	}
}

// A JPEG counts as the same content as a copy that differs in metadata only.
func TestCopyCountsJPEG(t *testing.T) {
	d := indextest.New(t)
	for i, name := range []string{"a.jpg", "b.jpg"} {
		dbaccess.Exec(t, d, "INSERT INTO file (md5, sha256, sha256_noexif_jpeg, filesize) VALUES ('m"+name+"', 's"+name+"', 'img', "+string(rune('1'+i))+"00)")
	}
	dbaccess.Exec(t, d, "INSERT INTO dir (id, parent_id, name, name_lower) VALUES (1, NULL, '/', '/'), (2, 1, 'p', 'p')",
		"INSERT INTO instance (file_id, dir_id, filename, filename_lower, size) SELECT id, 2, substr(md5, 2), substr(md5, 2), filesize FROM file")
	got, err := d.CopyCounts("/p")
	if err != nil || !reflect.DeepEqual(got, map[string]int{"a.jpg": 2, "b.jpg": 2}) {
		t.Fatalf("CopyCounts = %v, %v", got, err)
	}
	keys, err := d.ContentKeys("/p")
	if err != nil || keys["a.jpg"] != "img" || keys["b.jpg"] != "img" {
		t.Fatalf("ContentKeys = %v, %v", keys, err)
	}
}

func TestSubtreeTotals(t *testing.T) {
	d := indextest.New(t)
	indextest.AddFile(t, d, "/m/a.txt", "abc")
	indextest.AddFile(t, d, "/m/sub/b.txt", "defgh")
	indextest.AddFile(t, d, "/other/c.txt", "z")
	indextest.AddUnhashed(t, d, "/m/sub/pending", 10)
	for p, want := range map[string][2]int64{"/": {4, 19}, "/m": {3, 18}, "/m/sub": {2, 15}, "/other": {1, 1}, "/absent": {0, 0}, "/m/a.txt": {0, 0}} {
		if files, bytes, err := d.SubtreeTotals(p); err != nil || files != want[0] || bytes != want[1] {
			t.Errorf("SubtreeTotals(%q) = %d, %d, %v; want %v", p, files, bytes, err, want)
		}
	}
}

func TestSubtreeTotalsOf(t *testing.T) {
	d := indextest.New(t)
	indextest.AddFile(t, d, "/m/a.txt", "abc")
	indextest.AddFile(t, d, "/m/sub/b.txt", "defgh")
	indextest.AddFile(t, d, "/m/sub/deep/c.txt", "ij")
	indextest.AddFile(t, d, "/other/e.txt", "z")
	indextest.AddTag(t, d, "/m", "red")
	indextest.AddTag(t, d, "/m/sub", "red")
	indextest.AddTag(t, d, "/other", "red")
	ms, err := d.TagMatches(context.Background(), []string{"red"}, true)
	if err != nil || len(ms.Matched) != 3 {
		t.Fatalf("TagMatches = %v, %v", ms.Matched, err)
	}
	want := map[string][2]int64{"/m": {3, 10}, "/m/sub": {2, 7}, "/other": {1, 1}}
	for id := range ms.Matched {
		var parts []string
		for n, ok := ms.Dirs[id], true; ok; n, ok = ms.Dirs[n.Parent], n.HasParent {
			parts = append([]string{n.Name}, parts...)
		}
		p := db.JoinParts(parts)
		files, bytes, err := d.SubtreeTotalsOf(id)
		pf, pb, perr := d.SubtreeTotals(p)
		if err != nil || perr != nil || files != pf || bytes != pb || [2]int64{files, bytes} != want[p] {
			t.Errorf("SubtreeTotalsOf(%s) = %d, %d, %v; SubtreeTotals = %d, %d, %v; want %v", p, files, bytes, err, pf, pb, perr, want[p])
		}
	}
}

func TestPathBasedForms(t *testing.T) {
	d := indextest.New(t)
	indextest.AddFile(t, d, "/m/a/x.txt", "x")
	indextest.AddFile(t, d, "/m/a/b/y.txt", "y")
	indextest.AddFile(t, d, "/m/z.txt", "z")
	for p, want := range map[string]struct {
		recursive bool
		n         int
	}{"/m": {false, 1}, "/m/a": {true, 2}, "/absent": {true, 0}} {
		if got, err := d.FilesUnder(p, want.recursive); err != nil || len(got) != want.n {
			t.Errorf("FilesUnder(%q) = %+v, %v; want %d", p, got, err, want.n)
		}
	}
	files, subdirs, err := d.ListDir("/m")
	if err != nil || len(files) != 1 || len(subdirs) != 1 || subdirs[0].Name != "a" {
		t.Errorf("ListDir = %+v %+v, %v", files, subdirs, err)
	}
	if files, subdirs, err = d.ListDir("/absent"); err != nil || files != nil || subdirs != nil {
		t.Errorf("ListDir(absent) = %+v %+v, %v", files, subdirs, err)
	}
	target, err := d.TreeTarget("/m/a")
	if err != nil || len(target.Instances) != 2 || len(target.Dirs) != 2 {
		t.Errorf("TreeTarget = %+v, %v", target, err)
	}
	if target, err = d.TreeTarget("/absent"); err != nil || len(target.Instances) != 0 || len(target.Dirs) != 0 {
		t.Errorf("TreeTarget(absent) = %+v, %v", target, err)
	}
}

func TestTagMatches(t *testing.T) {
	d := indextest.New(t)
	indextest.AddFiles(t, d,
		indextest.File{Path: "/m/shore/wave.jpg", Content: "wave", Tags: []string{"beach", "summer"}},
		indextest.File{Path: "/m/shore/sand.jpg", Content: "sand", Tags: []string{"beach"}},
		indextest.File{Path: "/m/town/cafe.jpg", Content: "cafe", Tags: []string{"summer"}},
		indextest.File{Path: "/m/town/street.jpg", Content: "street"},
	)
	indextest.AddUnhashed(t, d, "/m/shore/pending.jpg", 3)
	indextest.AddTag(t, d, "/m/shore/pending.jpg", "beach")
	if err := d.RecordDirs([]string{"/m/town/old"}); err != nil {
		t.Fatal(err)
	}
	indextest.AddTag(t, d, "/m/town/old", "beach")

	names := func(ms db.TagMatches) (files, matched, dirs []string) {
		path := func(id db.DirID) string {
			var parts []string
			for n, ok := ms.Dirs[id], true; ok; n, ok = ms.Dirs[n.Parent], n.HasParent {
				parts = append([]string{n.Name}, parts...)
			}
			return db.JoinParts(parts)
		}
		for id, list := range ms.Files {
			for _, f := range list {
				files = append(files, db.JoinParts([]string{path(id), f.Name}))
				if f.Mtime.IsZero() || f.Size == 0 {
					t.Errorf("%s has no mtime or size: %+v", f.Name, f)
				}
			}
		}
		for id := range ms.Matched {
			matched = append(matched, path(id))
		}
		for id := range ms.Dirs {
			dirs = append(dirs, path(id))
		}
		slices.Sort(files)
		slices.Sort(matched)
		slices.Sort(dirs)
		return
	}
	ctx := context.Background()
	for _, c := range []struct {
		tags                 []string
		all                  bool
		files, matched, dirs []string
	}{
		{[]string{"beach"}, true, []string{"/m/shore/pending.jpg", "/m/shore/sand.jpg", "/m/shore/wave.jpg"}, []string{"/m/town/old"}, []string{"/", "/m", "/m/shore", "/m/town", "/m/town/old"}},
		{[]string{"beach", "summer"}, true, []string{"/m/shore/wave.jpg"}, nil, []string{"/", "/m", "/m/shore"}},
		{[]string{"beach", "summer"}, false, []string{"/m/shore/pending.jpg", "/m/shore/sand.jpg", "/m/shore/wave.jpg", "/m/town/cafe.jpg"}, []string{"/m/town/old"}, []string{"/", "/m", "/m/shore", "/m/town", "/m/town/old"}},
		{[]string{"beach", "unknown"}, true, nil, nil, nil},
		{[]string{"beach", "unknown"}, false, []string{"/m/shore/pending.jpg", "/m/shore/sand.jpg", "/m/shore/wave.jpg"}, []string{"/m/town/old"}, []string{"/", "/m", "/m/shore", "/m/town", "/m/town/old"}},
		{[]string{"unknown"}, false, nil, nil, nil},
		{nil, true, nil, nil, nil},
	} {
		ms, err := d.TagMatches(ctx, c.tags, c.all)
		if err != nil {
			t.Fatal(err)
		}
		files, matched, dirs := names(ms)
		if !slices.Equal(files, c.files) || !slices.Equal(matched, c.matched) || !slices.Equal(dirs, c.dirs) {
			t.Errorf("TagMatches(%v, all=%v) = %q %q %q; want %q %q %q", c.tags, c.all, files, matched, dirs, c.files, c.matched, c.dirs)
		}
	}
	// dir ids are comparable keys: the same dir has one id
	ms, _ := d.TagMatches(ctx, []string{"beach"}, true)
	if keys := slices.Collect(maps.Keys(ms.Files)); len(keys) != 1 {
		t.Errorf("files by dir: %v", keys)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := d.TagMatches(cancelled, []string{"beach"}, true); err == nil {
		t.Error("a cancelled TagMatches must fail")
	}
}

func TestRecordedModTime(t *testing.T) {
	d := indextest.New(t)
	indextest.AddFile(t, d, "/m/a.txt", "a")
	rec, err := d.DirFiles("/m")
	if err != nil {
		t.Fatal(err)
	}
	if r := rec["a.txt"]; !r.HasMtime() || !r.ModTime().Equal(indextest.Mtime) || !r.Same(1, indextest.Mtime) {
		t.Errorf("Recorded = %+v, mtime %v", r, r.ModTime())
	}
	dbaccess.Exec(t, d, "UPDATE instance SET mtime = NULL")
	if rec, err = d.DirFiles("/m"); err != nil || rec["a.txt"].HasMtime() || !rec["a.txt"].ModTime().IsZero() {
		t.Errorf("a NULL mtime: %+v, %v", rec["a.txt"], err)
	}
}

func TestTagNames(t *testing.T) {
	d := indextest.New(t)
	indextest.AddFile(t, d, "/m/a", "a")
	indextest.AddTag(t, d, "/m/a", "zebra")
	indextest.AddTag(t, d, "/m/a", "apple")
	if got, err := d.TagNames(context.Background()); err != nil || !slices.Equal(got, []string{"apple", "zebra"}) {
		t.Errorf("TagNames = %v, %v", got, err)
	}
}

// Sampled marks a fast-hashed file in every listing, and NoHash a subdir holding a file with
// neither a full hash nor a sample.
func TestSampledListings(t *testing.T) {
	d := indextest.New(t)
	for _, p := range []string{"/m/done/kettle", "/m/fast/candle", "/m/mixed/saddle", "/m/mixed/anchor", "/m/pillow", "/m/bottle", "/m/ribbon"} {
		indextest.AddFile(t, d, p, p)
	}
	indextest.MarkSampled(t, d, "/m/fast/candle")
	indextest.MarkSampled(t, d, "/m/mixed/saddle")
	indextest.MarkUnhashed(t, d, "/m/mixed/anchor")
	indextest.MarkSampled(t, d, "/m/pillow")
	indextest.MarkUnhashed(t, d, "/m/bottle")
	indextest.AddTag(t, d, "/m/pillow", "soft")
	checkUnhashed(t, d)

	type state struct{ hashed, sampled bool }
	want := map[string]state{"bottle": {}, "pillow": {sampled: true}, "ribbon": {hashed: true}}
	check := func(from, name string, hashed, sampled bool) {
		t.Helper()
		if got := (state{hashed, sampled}); got != want[name] {
			t.Errorf("%s %s = %+v, want %+v", from, name, got, want[name])
		}
	}
	files, subdirs, err := d.ListDir("/m")
	if err != nil || len(files) != 3 {
		t.Fatalf("ListDir = %v, %v", files, err)
	}
	for _, f := range files {
		check("ListDir", f.Name, f.Hashed, f.Sampled)
	}
	entries, err := d.FilesUnder("/m", false)
	if err != nil || len(entries) != 3 {
		t.Fatalf("FilesUnder = %v, %v", entries, err)
	}
	for _, e := range entries {
		name := filepath.Base(e.Path)
		check("FilesUnder", name, e.Hashed, e.Sampled)
		check("Entry.Recorded", name, e.Recorded().Hashed, e.Recorded().Sampled)
	}
	recorded, err := d.DirFiles("/m")
	if err != nil {
		t.Fatal(err)
	}
	for name := range want {
		check("DirFiles", name, recorded[name].Hashed, recorded[name].Sampled)
		info, found, err := d.FileInfo("/m/" + name)
		if err != nil || !found {
			t.Fatalf("FileInfo %s: %v, %v", name, found, err)
		}
		check("FileInfo", name, info.Hashed, info.Sampled)
		check("FileRecord.Recorded", name, info.Recorded().Hashed, info.Recorded().Sampled)
		hits, err := d.FindByName(name, "/m", true, false)
		if err != nil || len(hits) != 1 {
			t.Fatalf("FindByName %s = %v, %v", name, hits, err)
		}
		check("FindByName", name, hits[0].Hashed, hits[0].Sampled)
	}
	matches, err := d.TagMatches(context.Background(), []string{"soft"}, true)
	if err != nil || len(matches.Files) != 1 {
		t.Fatalf("TagMatches = %v, %v", matches.Files, err)
	}
	for _, fs := range matches.Files {
		check("TagMatches", fs[0].Name, fs[0].Hashed, fs[0].Sampled)
	}

	dirs := map[string][2]bool{"done": {false, false}, "fast": {true, false}, "mixed": {true, true}}
	byName, err := d.Subdirs("/m")
	if err != nil || len(subdirs) != len(dirs) || len(byName) != len(dirs) {
		t.Fatalf("subdirs = %v, %v, %v", subdirs, byName, err)
	}
	for _, s := range subdirs {
		for _, got := range []db.ListedDir{s, byName[s.Name]} {
			if flags := [2]bool{got.Unhashed, got.NoHash}; flags != dirs[s.Name] {
				t.Errorf("%s: Unhashed, NoHash = %v, want %v", s.Name, flags, dirs[s.Name])
			}
		}
	}
}
