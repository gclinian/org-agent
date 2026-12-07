// Package postgres implements every storage port of org-agent on
// PostgreSQL 16 with pgx v5: tasks and their audit log, the employee
// directory, the durable inbound-event inbox, the supervisor conversation
// log, and the mock CRM and calendar. It also applies the embedded schema migrations (package
// migrations) and refreshes the demo seed.
//
// All repositories are thin structs over a shared *pgxpool.Pool, safe for
// concurrent use by many goroutines and many service replicas. Compare-and-
// swap operations put every precondition into the WHERE clause of a short
// transaction, so the database, not the process, arbitrates races.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/gclinian/org-agent/internal/ports"
)

// Config configures Open.
type Config struct {
	// URL is a postgres:// connection URL. It may contain a password and is
	// never logged.
	URL string
	// MaxConns caps the pool size; zero keeps the pgx default (or the
	// pool_max_conns URL parameter).
	MaxConns int32
	// MinConns is the number of idle connections the pool keeps open.
	MinConns int32
	// ConnectTimeout bounds how long Open keeps retrying to reach the
	// database (it may still be starting). Zero means only ctx bounds it.
	ConnectTimeout time.Duration
	// DialTimeout bounds a single connection attempt; zero means 5 seconds
	// unless the URL sets connect_timeout.
	DialTimeout time.Duration
	// MaxConnLifetime and MaxConnIdleTime recycle pooled connections; zero
	// keeps the pgx defaults.
	MaxConnLifetime time.Duration
	MaxConnIdleTime time.Duration
	// Logger receives retry and connection messages; nil means slog.Default().
	Logger *slog.Logger
}

// Backoff bounds of Open's retry loop.
const (
	initialBackoff     = 200 * time.Millisecond
	maxBackoff         = 5 * time.Second
	defaultDialTimeout = 5 * time.Second
)

// Open parses cfg.URL, applies the pool settings and pings the database,
// retrying with exponential backoff until it answers, cfg.ConnectTimeout
// elapses or ctx is done. The caller owns the returned pool and must Close
// it.
func Open(ctx context.Context, cfg Config) (*pgxpool.Pool, error) {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	pcfg, err := pgxpool.ParseConfig(cfg.URL)
	if err != nil {
		// pgconn redacts the password in parse errors.
		return nil, fmt.Errorf("postgres: open: parse database url: %w", err)
	}
	if cfg.MaxConns > 0 {
		pcfg.MaxConns = cfg.MaxConns
	}
	if cfg.MinConns > 0 {
		pcfg.MinConns = cfg.MinConns
	}
	if cfg.MaxConnLifetime > 0 {
		pcfg.MaxConnLifetime = cfg.MaxConnLifetime
	}
	if cfg.MaxConnIdleTime > 0 {
		pcfg.MaxConnIdleTime = cfg.MaxConnIdleTime
	}
	switch {
	case cfg.DialTimeout > 0:
		pcfg.ConnConfig.ConnectTimeout = cfg.DialTimeout
	case pcfg.ConnConfig.ConnectTimeout == 0:
		pcfg.ConnConfig.ConnectTimeout = defaultDialTimeout
	}

	if cfg.ConnectTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cfg.ConnectTimeout)
		defer cancel()
	}

	pool, err := pgxpool.NewWithConfig(ctx, pcfg)
	if err != nil {
		return nil, fmt.Errorf("postgres: open: create pool: %w", err)
	}
	target := slog.Group("database",
		slog.String("host", pcfg.ConnConfig.Host),
		slog.Int("port", int(pcfg.ConnConfig.Port)),
		slog.String("name", pcfg.ConnConfig.Database),
		slog.String("user", pcfg.ConnConfig.User))

	backoff := initialBackoff
	for attempt := 1; ; attempt++ {
		err := pool.Ping(ctx)
		if err == nil {
			logger.Info("connected to postgres", target, slog.Int("attempts", attempt))
			return pool, nil
		}
		if ctx.Err() != nil {
			pool.Close()
			return nil, fmt.Errorf("postgres: open: database unreachable after %d attempts: %w", attempt, errors.Join(ctx.Err(), err))
		}
		logger.Warn("postgres not ready, retrying", target,
			slog.Int("attempt", attempt), slog.Duration("backoff", backoff), slog.String("error", err.Error()))
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			pool.Close()
			return nil, fmt.Errorf("postgres: open: database unreachable after %d attempts: %w", attempt, errors.Join(ctx.Err(), err))
		case <-timer.C:
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

// Pinger is a ports.Pinger over a pool; GET /readyz uses it.
type Pinger struct {
	pool *pgxpool.Pool
}

var _ ports.Pinger = (*Pinger)(nil)

// NewPinger returns a Pinger for pool.
func NewPinger(pool *pgxpool.Pool) *Pinger {
	return &Pinger{pool: pool}
}

// Ping implements ports.Pinger.
func (p *Pinger) Ping(ctx context.Context) error {
	if err := p.pool.Ping(ctx); err != nil {
		return fmt.Errorf("postgres: ping: %w", err)
	}
	return nil
}

// Option customises a repository.
type Option func(*options)

type options struct {
	clock ports.Clock
}

// WithClock sets the source of "now" used for defaults such as a missing
// CreatedAt or an inbox record's receive time. The default is the system
// clock.
func WithClock(clock ports.Clock) Option {
	return func(o *options) {
		if clock != nil {
			o.clock = clock
		}
	}
}

func buildOptions(opts []Option) options {
	o := options{clock: ports.SystemClock{}}
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// PostgreSQL error codes this package reacts to.
const (
	codeUniqueViolation     = "23505"
	codeForeignKeyViolation = "23503"
	codeDeadlockDetected    = "40P01"
)

func pgCode(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

// execer is what *pgxpool.Pool, *pgxpool.Conn and pgx.Tx have in common
// for statements without a result set.
type execer interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

// notFound maps pgx.ErrNoRows to ports.ErrNotFound and leaves other errors
// as they are.
func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ports.ErrNotFound
	}
	return err
}

// inTx runs fn in a transaction on pool and commits when fn returns nil.
func inTx(ctx context.Context, pool *pgxpool.Pool, fn func(pgx.Tx) error) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	if err := fn(tx); err != nil {
		// Rollback after a failure is best effort: the original error is the
		// one that matters, and a broken connection is discarded by the pool.
		_ = tx.Rollback(context.WithoutCancel(ctx))
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// utc returns t in UTC; the zero time stays zero.
func utc(t time.Time) time.Time {
	if t.IsZero() {
		return t
	}
	return t.UTC()
}

// utcPtr returns a copy of *t in UTC, or nil.
func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// nullTime turns the zero time into SQL NULL.
func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

// nullString turns the empty string into SQL NULL.
func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}
