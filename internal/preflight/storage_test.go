package preflight

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/gclinian/org-agent/internal/adapters/storage/postgres"
	"github.com/gclinian/org-agent/internal/config"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/migrations"
)

func TestCompareMigrations(t *testing.T) {
	files, err := embeddedMigrations(fstest.MapFS{
		"0001_init.sql":    {Data: []byte("a")},
		"0002_more.sql":    {Data: []byte("b")},
		"R__demo_data.sql": {Data: []byte("seed")},
	})
	if err != nil || len(files) != 2 || files[0].version != 1 || files[1].file != "0002_more.sql" {
		t.Fatalf("embedded = %+v, %v", files, err)
	}
	sum1, sum2 := files[0].checksum, files[1].checksum
	cases := []struct {
		name    string
		applied map[int]string
		status  Status
		want    string
	}{
		{"empty database", map[int]string{}, Warn, "2 個 migration 會在伺服器啟動時自動套用"},
		{"one pending", map[int]string{1: sum1}, Warn, "0002_more.sql"},
		{"up to date", map[int]string{1: sum1, 2: sum2}, Pass, "都已套用"},
		{"changed file", map[int]string{1: "different", 2: sum2}, Fail, "0001_init.sql"},
		{"newer database", map[int]string{1: sum1, 2: sum2, 3: "x"}, Warn, "0003"},
	}
	for _, c := range cases {
		r := compareMigrations(files, c.applied, "16.4")
		if r.Status != c.status || !strings.Contains(r.Detail, c.want) || !strings.Contains(r.Detail, "PostgreSQL 16.4") {
			t.Errorf("%s: %+v", c.name, r)
		}
	}
}

func TestMemoryStorageIsReported(t *testing.T) {
	rs := inspectStorage(context.Background(), config.Config{Storage: config.StorageConfig{Driver: config.StorageMemory}})
	if len(rs) != 1 || rs[0].Status != Pass || !strings.Contains(rs[0].Detail, "記憶體") {
		t.Fatalf("results = %+v", rs)
	}
}

func TestUnreachableDatabaseFails(t *testing.T) {
	rs := inspectStorage(context.Background(), config.Config{Storage: config.StorageConfig{
		Driver: config.StoragePostgres, DatabaseURL: "postgres://u:p@127.0.0.1:1/db?sslmode=disable&connect_timeout=1",
		ConnectTimeout: time.Second,
	}})
	if len(rs) != 1 || rs[0].Status != Fail || !strings.Contains(hintsText(rs[0]), "DATABASE_URL") {
		t.Fatalf("results = %+v", rs)
	}
}

// TestPostgresIsInspectedReadOnly: against a fresh schema the check reports
// every migration pending and creates nothing (not even schema_migrations);
// after the server's Migrate it passes, and a tampered checksum fails.
func TestPostgresIsInspectedReadOnly(t *testing.T) {
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	schema := "preflight_" + strings.ReplaceAll(domain.NewID(), "-", "")[:16]
	conn, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, `CREATE SCHEMA "`+schema+`"`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = conn.Exec(context.Background(), `DROP SCHEMA "`+schema+`" CASCADE`) })
	u, _ := url.Parse(base)
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	cfg := config.Config{Storage: config.StorageConfig{Driver: config.StoragePostgres, DatabaseURL: u.String(), ConnectTimeout: 10 * time.Second}}

	files, _ := embeddedMigrations(migrations.FS)
	rs := inspectStorage(ctx, cfg)
	if len(rs) != 1 || rs[0].Status != Warn || !strings.Contains(rs[0].Detail, "資料庫是空的") {
		t.Fatalf("fresh schema: %+v", rs)
	}
	var tables int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_schema = $1`, schema).Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("the check created %d tables (%v); it must not write", tables, err)
	}

	pool, err := postgres.Open(ctx, postgres.Config{URL: u.String()})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := postgres.Migrate(ctx, pool, nil); err != nil {
		t.Fatal(err)
	}
	if rs := inspectStorage(ctx, cfg); rs[0].Status != Pass || !strings.Contains(rs[0].Detail, "都已套用") {
		t.Fatalf("migrated schema: %+v (embedded %d)", rs, len(files))
	}

	last := files[len(files)-1]
	if _, err := conn.Exec(ctx, `DELETE FROM "`+schema+`".schema_migrations WHERE version = $1`, last.version); err != nil {
		t.Fatal(err)
	}
	if rs := inspectStorage(ctx, cfg); rs[0].Status != Warn || !strings.Contains(rs[0].Detail, last.file) {
		t.Fatalf("one pending: %+v", rs)
	}
	if _, err := conn.Exec(ctx, `UPDATE "`+schema+`".schema_migrations SET checksum = 'tampered' WHERE version = 1`); err != nil {
		t.Fatal(err)
	}
	if rs := inspectStorage(ctx, cfg); rs[0].Status != Fail {
		t.Fatalf("tampered: %+v", rs)
	}
}
