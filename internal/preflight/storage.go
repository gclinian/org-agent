package preflight

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/gclinian/org-agent/internal/adapters/storage/postgres"
	"github.com/gclinian/org-agent/internal/config"
	"github.com/gclinian/org-agent/migrations"
)

// storageConnectTimeout bounds how long the check waits for the database;
// the server waits DB_CONNECT_TIMEOUT, but a self-check should answer fast.
const storageConnectTimeout = 10 * time.Second

// inspectStorage connects to the configured database read-only and reports
// pending migrations; the memory backend is reported as such.
func inspectStorage(ctx context.Context, cfg config.Config) []Result {
	const title = "資料庫"
	if cfg.Storage.Driver == config.StorageMemory {
		return []Result{pass(title, "記憶體儲存（STORAGE_DRIVER=memory）：不需連線；資料在重啟後消失，只適合本機 demo")}
	}
	timeout := storageConnectTimeout
	if cfg.Storage.ConnectTimeout > 0 {
		timeout = min(timeout, cfg.Storage.ConnectTimeout)
	}
	pool, err := postgres.Open(ctx, postgres.Config{
		URL: cfg.Storage.DatabaseURL, MaxConns: 2, ConnectTimeout: timeout,
		Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		return []Result{fail(title, "無法連線到 PostgreSQL："+clip(oneLine(err.Error()), 200),
			"確認 DATABASE_URL 的主機、埠號、帳號與密碼；用 docker compose 時先 docker compose up -d postgres，本機執行時主機是 localhost（埠號見 POSTGRES_PORT）")}
	}
	defer pool.Close()
	return []Result{schemaResult(ctx, pool)}
}

// schemaResult reads the applied migrations in a READ ONLY transaction and
// compares them with the embedded ones.
func schemaResult(ctx context.Context, pool *pgxpool.Pool) Result {
	const title = "資料庫"
	files, err := embeddedMigrations(migrations.FS)
	if err != nil {
		return fail(title, "讀取內建 migration 失敗："+err.Error())
	}
	applied, version, err := appliedMigrations(ctx, pool)
	if err != nil {
		return fail(title, "已連線，但無法讀取 schema_migrations："+clip(oneLine(err.Error()), 200),
			"確認 DATABASE_URL 的帳號有讀取權限，以及 search_path 指向正確的 schema")
	}
	return compareMigrations(files, applied, version)
}

// migrationFile is one embedded versioned migration.
type migrationFile struct {
	version  int
	file     string
	checksum string
}

var versionedName = regexp.MustCompile(`^(\d{4})_[a-z0-9][a-z0-9_]*\.sql$`)

// embeddedMigrations lists the versioned migrations of fsys with the
// checksum the migrator records (hex SHA-256 of the file).
func embeddedMigrations(fsys fs.FS) ([]migrationFile, error) {
	names, err := fs.Glob(fsys, "*.sql")
	if err != nil {
		return nil, err
	}
	var out []migrationFile
	for _, name := range names {
		m := versionedName.FindStringSubmatch(name)
		if m == nil {
			continue
		}
		v, _ := strconv.Atoi(m[1])
		data, err := fs.ReadFile(fsys, name)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(data)
		out = append(out, migrationFile{version: v, file: name, checksum: hex.EncodeToString(sum[:])})
	}
	slices.SortFunc(out, func(a, b migrationFile) int { return a.version - b.version })
	return out, nil
}

// appliedMigrations returns version -> checksum from schema_migrations (an
// empty map when the table does not exist yet) and the server version,
// inside a READ ONLY transaction that is rolled back.
func appliedMigrations(ctx context.Context, pool *pgxpool.Pool) (map[int]string, string, error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var version string
	if err := tx.QueryRow(ctx, `SELECT current_setting('server_version')`).Scan(&version); err != nil {
		return nil, "", err
	}
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('schema_migrations') IS NOT NULL`).Scan(&exists); err != nil {
		return nil, "", err
	}
	done := map[int]string{}
	if !exists {
		return done, version, nil
	}
	rows, err := tx.Query(ctx, `SELECT version, checksum FROM schema_migrations`)
	if err != nil {
		return nil, "", err
	}
	var (
		v   int
		sum string
	)
	if _, err := pgx.ForEachRow(rows, []any{&v, &sum}, func() error { done[v] = sum; return nil }); err != nil {
		return nil, "", err
	}
	return done, version, nil
}

// compareMigrations turns the applied and embedded migrations into a result:
// a changed migration fails (the server refuses to start), pending ones are a
// warning (the server applies them at start), unknown newer ones a warning.
func compareMigrations(files []migrationFile, applied map[int]string, serverVersion string) Result {
	const title = "資料庫"
	var pending, changed []string
	known := map[int]bool{}
	for _, f := range files {
		known[f.version] = true
		sum, ok := applied[f.version]
		switch {
		case !ok:
			pending = append(pending, f.file)
		case sum != f.checksum:
			changed = append(changed, f.file)
		}
	}
	var unknown []string
	for v := range applied {
		if !known[v] {
			unknown = append(unknown, fmt.Sprintf("%04d", v))
		}
	}
	slices.Sort(unknown)
	server := "PostgreSQL " + serverVersion
	switch {
	case len(changed) > 0:
		return fail(title, fmt.Sprintf("%s，已套用的 migration 內容和這個版本不同：%s（伺服器會拒絕啟動）", server, strings.Join(changed, "、")),
			"不要修改已發布的 migration 檔；請還原檔案，或改用與資料庫相符的版本")
	case len(unknown) > 0:
		return warn(title, fmt.Sprintf("%s，資料庫已有這個版本不認得的 migration %s（較新的版本套用過）", server, strings.Join(unknown, "、")),
			"確認執行的是最新版本的 org-agent")
	case len(applied) == 0:
		return warn(title, fmt.Sprintf("%s 已連線；資料庫是空的，%d 個 migration 會在伺服器啟動時自動套用（preflight 不寫入）", server, len(pending)))
	case len(pending) > 0:
		return warn(title, fmt.Sprintf("%s 已連線；%d 個 migration 待套用：%s（伺服器啟動時會自動套用，preflight 不寫入）",
			server, len(pending), strings.Join(pending, "、")))
	default:
		return pass(title, "%s 已連線，%d 個 migration 都已套用", server, len(files))
	}
}
