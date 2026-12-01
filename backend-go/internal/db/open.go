package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// Open builds a *sql.DB from the SOCI-style config values and applies
// SQLite-friendly pragmas (WAL + busy_timeout) so reads never collide with the
// single writer. For an in-memory database it forces a single shared connection
// (matching the Python StaticPool).
//
// For a file database the pragmas go in the DSN, not through Exec: *sql.DB is a
// pool, and an Exec'd pragma reaches only the connection that ran it, so every
// other pooled connection had busy_timeout=0 and failed at once on contention.
// _txlock=immediate makes Begin take the write lock up front. Every transaction
// here writes, and a deferred one that reads first cannot be upgraded once
// another connection has committed: SQLite returns SQLITE_BUSY_SNAPSHOT (517)
// immediately, which busy_timeout does not retry.
//
// auto_vacuum is NOT a DSN pragma for a file database: setting it to full or
// incremental opens a write transaction, so every new pooled connection --
// the HTTP handlers' reads included -- queued behind the ingest writer and,
// past busy_timeout, failed the read with "database is locked (5)". Open sets
// it once, on a database that has no tables yet (initAutoVacuum), so the
// cleanup worker can shrink the file (vacuum.go); an existing database without
// auto-vacuum is converted by ConvertToIncrementalVacuum.
//
// PostgreSQL and MySQL DSNs are produced by SOCIToDSN, but their drivers are not
// blank-imported here; wire them in when those engines are actually deployed.
func Open(engine, connection string) (*sql.DB, error) {
	driver, dsn, err := SOCIToDSN(engine, connection)
	if err != nil {
		return nil, err
	}
	if driver != DriverSQLite {
		return nil, fmt.Errorf("engine %q: driver %q is not compiled in (sqlite only for now)", engine, driver)
	}

	memory := dsn == ":memory:"
	if memory {
		dsn = "file::memory:?cache=shared&_pragma=auto_vacuum(2)"
	} else {
		dsn += sqliteParams(dsn)
	}
	conn, err := sql.Open(DriverSQLite, dsn)
	if err != nil {
		return nil, err
	}
	if memory {
		// A single connection keeps the shared in-memory DB alive for the pool's
		// lifetime and serializes access.
		conn.SetMaxOpenConns(1)
	}
	if err := conn.Ping(); err != nil {
		conn.Close()
		return nil, err
	}
	if !memory {
		if err := initAutoVacuum(conn); err != nil {
			conn.Close()
			return nil, err
		}
	}
	return conn, nil
}

// initAutoVacuum gives a database without tables incremental auto-vacuum. The
// journal_mode pragma has already written page 1, so the mode takes a VACUUM
// to apply -- instant on an empty file. pragma and VACUUM share a connection.
func initAutoVacuum(conn *sql.DB) error {
	ctx := context.Background()
	c, err := conn.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	var tables int
	if err := c.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master").Scan(&tables); err != nil || tables > 0 {
		return err
	}
	var mode int64
	if err := c.QueryRowContext(ctx, "PRAGMA auto_vacuum").Scan(&mode); err != nil || mode == AutoVacuumIncremental {
		return err
	}
	if _, err := c.ExecContext(ctx, "PRAGMA auto_vacuum = INCREMENTAL"); err != nil {
		return err
	}
	_, err = c.ExecContext(ctx, "VACUUM")
	return err
}

// sqliteParams returns the query string that applies the per-connection
// settings, joined to any query the configured path already carries.
func sqliteParams(dsn string) string {
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	return sep + "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_txlock=immediate"
}
