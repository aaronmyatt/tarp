// Package record owns casts, the catalog, and search (design §4.3).
//
// Slice boundary: the only package that writes cast files or touches SQLite.
// Raw pane streams become asciicast v2 files (append-only, crash-safe, one
// writer per file ever — concurrency rule 4); the SQLite catalog and FTS5
// index (via modernc.org/sqlite, pure Go) make history searchable.
//
// The invariant that defines this slice: the recorder never drops bytes;
// browsers may (concurrency rule 3).
//
// Ref: https://docs.asciinema.org/manual/asciicast/v2/
// Ref: https://sqlite.org/fts5.html
package record
