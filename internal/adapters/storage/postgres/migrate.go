package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/gclinian/org-agent/migrations"
)

// ErrMigrationChanged is returned by Migrate when an already applied
// migration no longer matches its recorded checksum.
var ErrMigrationChanged = errors.New("applied migration was modified")

// migration is one versioned migration file.
type migration struct {
	version  int
	name     string // file name without the version prefix and extension
	file     string
	sql      string
	checksum string // hex SHA-256 of the file contents
}

var (
	versionedName  = regexp.MustCompile(`^(\d{4})_([a-z0-9][a-z0-9_]*)\.sql$`)
	repeatableName = regexp.MustCompile(`^R__([a-z0-9][a-z0-9_]*)\.sql$`)
)

// checksum returns the hex SHA-256 of a migration's contents.
func checksum(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// parseMigrations reads the versioned migrations at the root of fsys,
// ordered by version. Repeatable scripts (R__*.sql) are skipped; any other
// *.sql file name, a version of zero or a duplicate version is an error.
func parseMigrations(fsys fs.FS) ([]migration, error) {
	files, err := fs.Glob(fsys, "*.sql")
	if err != nil {
		return nil, fmt.Errorf("list migrations: %w", err)
	}
	var out []migration
	seen := map[int]string{}
	for _, file := range files {
		if repeatableName.MatchString(file) {
			continue
		}
		m := versionedName.FindStringSubmatch(file)
		if m == nil {
			return nil, fmt.Errorf("migration %q: name must be NNNN_name.sql or R__name.sql", file)
		}
		version, err := strconv.Atoi(m[1])
		if err != nil || version == 0 {
			return nil, fmt.Errorf("migration %q: invalid version %q", file, m[1])
		}
		if other, ok := seen[version]; ok {
			return nil, fmt.Errorf("migrations %q and %q share version %d", other, file, version)
		}
		seen[version] = file
		content, err := fs.ReadFile(fsys, file)
		if err != nil {
			return nil, fmt.Errorf("read migration %q: %w", file, err)
		}
		out = append(out, migration{
			version: version, name: m[2], file: file,
			sql: string(content), checksum: checksum(content),
		})
	}
	slices.SortFunc(out, func(a, b migration) int { return a.version - b.version })
	return out, nil
}

// Advisory lock that serialises schema changes (migrations and the demo
// seed) of one schema across replicas. The second key is derived from the
// current schema, so independent schemas in one database do not contend.
const schemaLockClass = 0x6f726761 // "orga"

// withSchemaLock runs fn on a dedicated pooled connection while holding the
// session-level advisory lock of the connection's current schema. The
// connection is held for the whole lifetime of the lock.
func withSchemaLock(ctx context.Context, pool *pgxpool.Pool, fn func(*pgxpool.Conn) error) (err error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire connection: %w", err)
	}
	const lockSQL = `SELECT pg_advisory_lock($1, hashtext(current_schema()))`
	const unlockSQL = `SELECT pg_advisory_unlock($1, hashtext(current_schema()))`
	if _, err := conn.Exec(ctx, lockSQL, int32(schemaLockClass)); err != nil {
		// The lock wait may have been interrupted half way: do not return a
		// connection in an unknown state to the pool.
		discard(conn)
		return fmt.Errorf("take schema lock: %w", err)
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		var released bool
		uerr := conn.QueryRow(unlockCtx, unlockSQL, int32(schemaLockClass)).Scan(&released)
		if uerr != nil || !released {
			// Closing the session is what finally drops a session lock.
			discard(conn)
			if uerr == nil {
				uerr = errors.New("lock was not held")
			}
			err = errors.Join(err, fmt.Errorf("release schema lock: %w", uerr))
			return
		}
		conn.Release()
	}()
	return fn(conn)
}

// discard closes the connection's session and releases it, so the pool
// drops it instead of reusing it.
func discard(conn *pgxpool.Conn) {
	closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = conn.Conn().Close(closeCtx) // best effort; the pool discards a closed connection either way
	conn.Release()
}

// Migrate applies the versioned migrations embedded in package migrations
// that the database does not have yet, in version order. It keeps the
// bookkeeping table schema_migrations (version, name, checksum, applied_at)
// and holds a session-level advisory lock throughout, so replicas starting
// at once apply every migration exactly once. Each migration runs in its own
// transaction together with its bookkeeping row. A migration that was
// applied earlier but whose file has changed since fails with
// ErrMigrationChanged before anything is applied. logger nil means
// slog.Default().
func Migrate(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger) error {
	_, err := migrateFS(ctx, pool, migrations.FS, logger)
	return err
}

// migrateFS is Migrate over an arbitrary file system. It returns the number
// of migrations applied.
func migrateFS(ctx context.Context, pool *pgxpool.Pool, fsys fs.FS, logger *slog.Logger) (int, error) {
	if logger == nil {
		logger = slog.Default()
	}
	all, err := parseMigrations(fsys)
	if err != nil {
		return 0, fmt.Errorf("postgres: migrate: %w", err)
	}
	applied := 0
	err = withSchemaLock(ctx, pool, func(conn *pgxpool.Conn) error {
		const createTable = `
			CREATE TABLE IF NOT EXISTS schema_migrations (
				version     INTEGER PRIMARY KEY,
				name        TEXT NOT NULL,
				checksum    TEXT NOT NULL,
				applied_at  TIMESTAMPTZ NOT NULL DEFAULT now()
			)`
		if _, err := conn.Exec(ctx, createTable); err != nil {
			return fmt.Errorf("create schema_migrations: %w", err)
		}
		done, err := appliedMigrations(ctx, conn)
		if err != nil {
			return err
		}
		known := make(map[int]bool, len(all))
		var pending []migration
		for _, m := range all {
			known[m.version] = true
			sum, ok := done[m.version]
			switch {
			case !ok:
				pending = append(pending, m)
			case sum != m.checksum:
				return fmt.Errorf("%s (version %d): %w: recorded checksum %.12s…, file %.12s…",
					m.file, m.version, ErrMigrationChanged, sum, m.checksum)
			}
		}
		for v := range done {
			if !known[v] {
				// A newer release already migrated this database (e.g. during
				// a rolling deploy). Its migrations must stay compatible.
				logger.Warn("database has a migration this build does not know", "version", v)
			}
		}
		for _, m := range pending {
			start := time.Now()
			if err := applyMigration(ctx, conn, m); err != nil {
				return err
			}
			applied++
			logger.Info("applied migration", "version", m.version, "name", m.name,
				"duration", time.Since(start).Round(time.Millisecond))
		}
		return nil
	})
	if err != nil {
		return applied, fmt.Errorf("postgres: migrate: %w", err)
	}
	if applied == 0 {
		logger.Debug("database schema is up to date", "migrations", len(all))
	}
	return applied, nil
}

// appliedMigrations returns version -> checksum of every applied migration.
func appliedMigrations(ctx context.Context, conn *pgxpool.Conn) (map[int]string, error) {
	rows, err := conn.Query(ctx, `SELECT version, checksum FROM schema_migrations`)
	if err != nil {
		return nil, fmt.Errorf("read schema_migrations: %w", err)
	}
	done := map[int]string{}
	var (
		version int
		sum     string
	)
	_, err = pgx.ForEachRow(rows, []any{&version, &sum}, func() error {
		done[version] = sum
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read schema_migrations: %w", err)
	}
	return done, nil
}

// applyMigration runs one migration and records it, atomically.
func applyMigration(ctx context.Context, conn *pgxpool.Conn, m migration) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("migration %s: begin: %w", m.file, err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }() // no-op after Commit
	// No arguments: the multi-statement script goes through the simple
	// query protocol.
	if _, err := tx.Exec(ctx, m.sql); err != nil {
		return fmt.Errorf("migration %s: %w", m.file, err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO schema_migrations (version, name, checksum) VALUES ($1, $2, $3)`,
		m.version, m.name, m.checksum); err != nil {
		return fmt.Errorf("migration %s: record: %w", m.file, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("migration %s: commit: %w", m.file, err)
	}
	return nil
}

// seedDay renders the reference day of the demo seed: today's calendar date
// in today's own location.
func seedDay(today time.Time) string {
	return today.Format(time.DateOnly)
}

// seedTimeZone returns a time zone specification PostgreSQL understands
// for loc, so the SQL seed computes its wall-clock times in the same zone as
// the Go fixtures (package demodata) and the tools. An IANA name (what
// time.LoadLocation accepts, with the same offsets as loc) is passed
// through. A zone with one fixed offset (time.FixedZone) becomes a POSIX
// specification such as "<+0800>-08:00", whose sign PostgreSQL reads
// west-positive. Anything else (time.Local with daylight saving time, an
// unknown name) is rejected, because PostgreSQL could only guess its rules.
func seedTimeZone(loc *time.Location, today time.Time) (string, error) {
	if loc == nil || loc == time.UTC {
		return "UTC", nil
	}
	name := loc.String()
	if name != "Local" && name != "" {
		if named, err := time.LoadLocation(name); err == nil && sameOffsets(named, loc, today) {
			return name, nil
		}
	}
	_, offset := today.In(loc).Zone()
	if !sameOffsets(time.FixedZone("", offset), loc, today) {
		return "", fmt.Errorf("time zone %q is neither an IANA name nor a fixed offset; load the location by name", name)
	}
	sign, posix := '+', '-' // POSIX offsets are positive west of Greenwich
	if offset < 0 {
		sign, posix, offset = '-', '+', -offset
	}
	hh, mm := offset/3600, offset%3600/60
	return fmt.Sprintf("<%c%02d%02d>%c%02d:%02d", sign, hh, mm, posix, hh, mm), nil
}

// sameOffsets reports whether a and b have the same UTC offset throughout
// the 400 days before and after today, which covers every date the seed
// computes.
func sameOffsets(a, b *time.Location, today time.Time) bool {
	for d := -400; d <= 400; d += 5 {
		at := today.AddDate(0, 0, d)
		_, oa := at.In(a).Zone()
		_, ob := at.In(b).Zone()
		if oa != ob {
			return false
		}
	}
	return true
}

// SeedDemoData (re)loads the demo quotations and calendar seed for the
// reference day today: its calendar date in today's location, which is also
// the time zone every seeded date and wall-clock time is computed in (pass
// a time in the application time zone, APP_TIMEZONE). The rows then equal
// the Go fixtures of package demodata for the same day and zone.
//
// It runs the repeatable script R__demo_data.sql in one transaction under
// the schema advisory lock. Quotations are upserted by id, seed meetings are
// replaced, and meetings created by agents are left alone. It is meant to be
// re-run whenever the local date changes while the service keeps running:
// a run writes about twenty rows, readers see either the previous or the
// new seed (never a mix), and concurrent runs from several replicas are
// serialised by the lock, so they neither deadlock nor duplicate rows.
// Migrate must have run first.
func SeedDemoData(ctx context.Context, pool *pgxpool.Pool, today time.Time) error {
	if today.IsZero() {
		return errors.New("postgres: seed demo data: zero reference day")
	}
	zone, err := seedTimeZone(today.Location(), today)
	if err != nil {
		return fmt.Errorf("postgres: seed demo data: %w", err)
	}
	script, err := fs.ReadFile(migrations.FS, migrations.DemoSeedFile)
	if err != nil {
		return fmt.Errorf("postgres: seed demo data: %w", err)
	}
	err = withSchemaLock(ctx, pool, func(conn *pgxpool.Conn) error {
		tx, err := conn.Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin: %w", err)
		}
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }() // no-op after Commit
		if _, err := tx.Exec(ctx, `SELECT set_config('org_agent.seed_today', $1, true), set_config('org_agent.seed_tz', $2, true)`,
			seedDay(today), zone); err != nil {
			return fmt.Errorf("set reference day: %w", err)
		}
		if _, err := tx.Exec(ctx, string(script)); err != nil {
			return fmt.Errorf("run %s: %w", migrations.DemoSeedFile, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit: %w", err)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("postgres: seed demo data for %s in %s: %w", seedDay(today), zone, err)
	}
	return nil
}
