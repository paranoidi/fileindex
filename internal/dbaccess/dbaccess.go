// Package dbaccess hands code inside this module the connection pools that package db keeps
// private, for test fixtures and the indextest package. It is not part of the public API: db
// owns the schema and every query, and consumers outside this module cannot import it.
package dbaccess

import "database/sql"

// SQL returns the read pool of a *db.DB (d is an any so this package need not import db).
// Set by package db when it is linked in.
var SQL func(d any) *sql.DB

// Write returns the write-transaction pool of a *db.DB, whose transactions start with BEGIN
// IMMEDIATE. Schema changes must go through it: the read pool's connections would otherwise
// parse DDL against the schema they cached before the change.
var Write func(d any) *sql.DB

// DirID resolves the dir at path to its id in a *db.DB: found is false for a path the index
// lacks. For tests that check or seed rows by dir id.
var DirID func(d any, path string) (id int64, found bool, err error)
