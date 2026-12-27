package dbaccess

import "testing"

// Exec runs fixture statements in one write transaction. Schema changes must go
// through the write pool: its connections would otherwise parse DDL (an ALTER
// TABLE in a migration) against the schema they cached before the fixture.
func Exec(t testing.TB, d any, qs ...string) {
	t.Helper()
	tx, err := Write(d).Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, q := range qs {
		if _, err := tx.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// SampledV15 turns a current schema back into v15: no sampled counts on dirs.
// Start of a v15 migration fixture.
const SampledV15 = `ALTER TABLE dir DROP COLUMN sampled_below;
DELETE FROM schema_version;
INSERT INTO schema_version (version) VALUES (15);
`

// MtimeV14 turns a current schema back into v14 (SampledV15, then instance.mtime as a TIMESTAMP
// column again, empty; a fixture sets text values). Start of a v14 migration fixture.
const MtimeV14 = SampledV15 + `ALTER TABLE instance ADD COLUMN mtime_text TIMESTAMP;
ALTER TABLE instance DROP COLUMN mtime;
ALTER TABLE instance RENAME COLUMN mtime_text TO mtime;
DELETE FROM schema_version;
INSERT INTO schema_version (version) VALUES (14);
`

// UnhashedV13 turns a current schema back into v13 (SampledV15, then no unhashed
// counts on dirs).
// Start of a v13 migration fixture.
const UnhashedV13 = SampledV15 + `ALTER TABLE dir DROP COLUMN unhashed_below;
DELETE FROM schema_version;
INSERT INTO schema_version (version) VALUES (13);
`

// PrintV12 turns a current schema back into v12 (UnhashedV13, then no directory
// prints). Start of a v12 migration fixture.
const PrintV12 = UnhashedV13 + `DROP TABLE dir_print_entry;
DROP TABLE dir_print_tag;
DROP TABLE dir_print;
DELETE FROM schema_version;
INSERT INTO schema_version (version) VALUES (12);
`

// SampleV11 turns a current schema back into v11 (PrintV12, then no sample tags,
// and the sample hash columns under their first-8-KB name). Start of a v11
// migration fixture.
const SampleV11 = PrintV12 + `DROP TABLE sample_tag;
DROP INDEX idx_file_sha256_sample;
ALTER TABLE file RENAME COLUMN sha256_sample TO sha256_8kb;
ALTER TABLE instance RENAME COLUMN sha256_sample TO sha256_8kb;
CREATE INDEX idx_file_sha256_8kb ON file(sha256_8kb);
DELETE FROM schema_version;
INSERT INTO schema_version (version) VALUES (11);
`

// FileTagsV10 turns a current schema back into v11 (SampleV11) and its file tags
// into v10's file_tag, as the start of building a fixture for a migration.
const FileTagsV10 = SampleV11 + `DROP TABLE content_tag;
DROP TABLE pending_tag;
CREATE TABLE file_tag (
    tag_id INTEGER NOT NULL,
    instance_id INTEGER NOT NULL,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (tag_id) REFERENCES tag(id) ON DELETE CASCADE,
    FOREIGN KEY (instance_id) REFERENCES instance(id) ON DELETE CASCADE,
    UNIQUE(tag_id, instance_id)
);
CREATE INDEX idx_file_tag_instance_id ON file_tag(instance_id);`
