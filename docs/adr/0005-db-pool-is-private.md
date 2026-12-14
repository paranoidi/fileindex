# The database pool is private; consumers use methods

`db.DB` used to embed `*sql.DB`, so paras-commander ran its own SQL against the schema: the copies, hash and first/last-seen columns, find by name, the tag view and the disk-usage totals. Nothing tied that SQL to the schema, so a schema change broke it at runtime and not at compile time. The mtime change to Unix nanoseconds did exactly that: a hand-written `CAST(i.mtime AS TEXT)` in the tag view compiled and then failed.

The pool is now a private field of `DB`, and no `database/sql` type appears in the exported API of `db` or `scan`. A consumer reads and writes the index only through methods, and fileindex owns every query and all knowledge of the schema. A query a consumer needs and the API lacks becomes a method here.

## The shape of the API

- **Paths in, opaque ids out.** Per-dir calls take a path (`ListDir`, `FilesUnder`, `CopyCounts`, `SubtreeTotals`, `TreeTarget`, `Duplicates` with a scope, ...); a path the index lacks answers empty and `IsDir` tells it from an empty dir. A dir id appears only in the tree-shaped result of `TagMatches`, as a comparable `DirID`; the only call that takes one back is `SubtreeTotalsOf`, which totals a matched dir without looking its path up again (a dir removed meanwhile totals zero).
- **Name search is one method.** `Search` takes `NameTerm`s (literal text, any-run, any-one, anchors, negation) and compiles them to LIKE and the trigram pre-filter itself. The caller keeps its own text grammar, and a `Keep` callback for filters the index cannot do, such as depth.
- **Mtimes are `time.Time`.** `Recorded` keeps its stored nanoseconds private and has `ModTime` and `HasMtime`; `ImportRow.Mtime` is a `time.Time`, zero when empty.
- **Test fixtures are a public package.** `indextest` seeds and inspects an index (`AddFile`, `AddTag`, `MarkUnhashed`, `FailOn`, `IsHashed`, ...), so a consumer's tests need no SQL either. It reaches the pool through `internal/dbaccess`, which only this module can import.
- **A test enforces it.** `TestNoSQLInExportedAPI` parses `db` and `scan` and fails when an exported declaration mentions `database/sql`.

## Considered options

- **Keep the embedded pool and document the tables.** Rejected: the compiler is the only check that cannot be skipped.
- **Export a `Querier` for read-only SQL.** Rejected: the consumer still writes SQL against the schema.
- **Ids in, as before.** Rejected: a consumer resolved a path to an id only to pass it to the next call, 18 times, and the id exposed the shape of the dir table.

## Consequences

- A schema change is fixed in `db` and `indextest`, and cannot break a consumer that compiles.
- This is a breaking change for every consumer of `db.DB`'s embedded methods, `db.Querier`, the `*int64` dir helpers (`DirByPath`, `TreeIDs`, ...) and the `sql.NullInt64` mtimes; fileindex v0.8.0.
- Tests of `db` itself that check rows directly use test-only methods (`export_test.go`) or `internal/dbaccess`.
