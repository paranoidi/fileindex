package indextest_test

import (
	"context"
	"testing"

	"github.com/paranoidi/fileindex/db"
	"github.com/paranoidi/fileindex/indextest"
)

func TestFixtures(t *testing.T) {
	d := indextest.New(t)
	indextest.AddFile(t, d, "/m/a.txt", "alpha")
	indextest.AddUnhashed(t, d, "/m/sub/b.txt", 5)
	if full, sample := indextest.IsHashed(t, d, "/m/a.txt"); !full || sample {
		t.Errorf("hashed file: full %v sample %v", full, sample)
	}
	if full, sample := indextest.IsHashed(t, d, "/m/sub/b.txt"); full || sample {
		t.Errorf("unhashed file: full %v sample %v", full, sample)
	}
	if subs, _ := d.Subdirs("/m"); !subs["sub"].Unhashed {
		t.Error("AddUnhashed must count the file in the dirs above")
	}

	indextest.MarkUnhashed(t, d, "/m/a.txt")
	if full, _ := indextest.IsHashed(t, d, "/m/a.txt"); full {
		t.Error("MarkUnhashed left the file hashed")
	}
	if st, err := d.Stats(); err != nil || st.Unhashed != 2 {
		t.Errorf("Stats = %+v, %v", st, err)
	}

	indextest.AddTag(t, d, "/m/sub", "blue")
	indextest.AddTag(t, d, "/m/sub/b.txt", "red")
	if got, err := d.EntryTags("/m", []string{"sub"}); err != nil || len(got["sub"]) != 1 {
		t.Errorf("dir tags = %v, %v", got, err)
	}
	if ms, err := d.TagMatches(context.Background(), []string{"red"}, true); err != nil || len(ms.Files) != 1 {
		t.Errorf("file tag = %+v, %v", ms, err)
	}

	indextest.SetSchemaVersion(t, d, db.SchemaVersion+1)
	if err := d.RequireSchema(); err != db.ErrNewerSchema {
		t.Errorf("RequireSchema = %v", err)
	}
	indextest.SetSchemaVersion(t, d, db.SchemaVersion)
	if err := d.RequireSchema(); err != nil {
		t.Errorf("RequireSchema = %v", err)
	}
}

func TestFailOn(t *testing.T) {
	d := indextest.New(t)
	indextest.AddFile(t, d, "/m/a/x.txt", "x")
	indextest.FailOn(t, d, "instance", "DELETE")
	indextest.FailOn(t, d, "dir", "UPDATE OF parent_id")
	if _, err := d.RemoveInstance("/m/a/x.txt"); err == nil {
		t.Error("deleting an instance must be refused")
	}
	if _, err := d.Move("/m/a", "/m/b", nil); err == nil {
		t.Error("moving a dir must be refused")
	}
}

func TestAddFilesInOneTransaction(t *testing.T) {
	d := indextest.New(t)
	ids := indextest.AddFiles(t, d,
		indextest.File{Path: "/m/a", Content: "same", Tags: []string{"t"}},
		indextest.File{Path: "/n/b", Content: "same"})
	if len(ids) != 2 || ids[0] == ids[1] {
		t.Errorf("ids = %v", ids)
	}
	if got, err := d.CopyCounts("/n"); err != nil || got["b"] != 2 {
		t.Errorf("CopyCounts = %v, %v", got, err)
	}
	if got, err := d.EntryTags("/n", []string{"b"}); err != nil || len(got["b"]) != 1 {
		t.Errorf("tags follow the content: %v, %v", got, err)
	}
}

func TestMarkSampled(t *testing.T) {
	d := indextest.New(t)
	indextest.AddFile(t, d, "/m/harbor", "harbor")
	indextest.AddUnhashed(t, d, "/m/meadow", 3)
	for _, p := range []string{"/m/harbor", "/m/meadow"} {
		indextest.MarkSampled(t, d, p)
		if full, sample := indextest.IsHashed(t, d, p); full || !sample {
			t.Errorf("%s: full %v, sample %v", p, full, sample)
		}
	}
	subs, err := d.Subdirs("/")
	if err != nil || !subs["m"].Unhashed || subs["m"].NoHash {
		t.Errorf("Subdirs = %+v, %v", subs, err)
	}
}
