package preflight

import (
	"context"
	"encoding/binary"
	"io"
	"net"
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

// fakePasswordServer is a PostgreSQL server that asks every client for a
// cleartext password and then refuses it, as a server does for a wrong
// password. It returns the server's host:port.
func fakePasswordServer(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	msg := func(typ byte, body []byte) []byte {
		out := []byte{typ, 0, 0, 0, 0}
		binary.BigEndian.PutUint32(out[1:], uint32(len(body)+4))
		return append(out, body...)
	}
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				var size [4]byte
				if _, err := io.ReadFull(conn, size[:]); err != nil {
					return
				}
				if _, err := io.ReadFull(conn, make([]byte, binary.BigEndian.Uint32(size[:])-4)); err != nil {
					return
				}
				if _, err := conn.Write(msg('R', []byte{0, 0, 0, 3})); err != nil { // AuthenticationCleartextPassword
					return
				}
				var head [5]byte
				if _, err := io.ReadFull(conn, head[:]); err != nil {
					return
				}
				if _, err := io.ReadFull(conn, make([]byte, binary.BigEndian.Uint32(head[1:])-4)); err != nil {
					return
				}
				fields := "SFATAL\x00VFATAL\x00C28P01\x00Mpassword authentication failed for user \"orgagent\"\x00\x00"
				_, _ = conn.Write(msg('E', []byte(fields)))
			}()
		}
	}()
	return l.Addr().String()
}

// TestDatabaseErrorsNeverShowThePassword: pgconn leaves the password out of
// its errors, so preflight need not mask a short DATABASE_URL password: the
// raw (unredacted) storage result of a refused password and of an
// unreachable host never contains it.
func TestDatabaseErrorsNeverShowThePassword(t *testing.T) {
	const password = "Zk4-qW8-pX2r"
	unreachable := func() string {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := l.Addr().String()
		l.Close()
		return addr
	}()
	for name, host := range map[string]string{"wrong password": fakePasswordServer(t), "unreachable host": unreachable} {
		t.Run(name, func(t *testing.T) {
			rs := inspectStorage(context.Background(), config.Config{Storage: config.StorageConfig{
				Driver:         config.StoragePostgres,
				DatabaseURL:    "postgres://orgagent:" + password + "@" + host + "/orgagent?sslmode=disable&connect_timeout=1",
				ConnectTimeout: time.Second,
			}})
			if len(rs) != 1 || rs[0].Status != Fail {
				t.Fatalf("results = %+v", rs)
			}
			text := rs[0].Detail + "\n" + hintsText(rs[0])
			if strings.Contains(text, password) || strings.Contains(text, password[:6]) {
				t.Errorf("the result shows the password:\n%s", text)
			}
			if name == "wrong password" && !strings.Contains(text, "FATAL: password auth") {
				t.Errorf("the result does not say the password was refused:\n%s", text)
			}
		})
	}
}

// TestDatabaseUserAndNameStayReadable: with the shipped DATABASE_URL, whose
// password equals its user and database name, preflight's database messages
// keep user=orgagent database=orgagent; a distinct long password is still
// masked wherever it appears, and a short one is not treated as a secret.
func TestDatabaseUserAndNameStayReadable(t *testing.T) {
	const detail = "無法連線到 PostgreSQL：failed to connect to `user=orgagent database=orgagent`: 127.0.0.1:5432"
	run := func(databaseURL, extra string) string {
		cfg := config.Config{Storage: config.StorageConfig{Driver: config.StoragePostgres, DatabaseURL: databaseURL}}
		return newRedactor(cfg).result(Result{Title: "資料庫", Status: Fail, Detail: detail + extra}).Detail
	}
	for _, u := range []string{
		"postgres://orgagent:orgagent@localhost:5432/orgagent?sslmode=disable",
		"postgres://app:orgagent@localhost:5432/orgagent",
		"postgres://orgagent:orgagent@localhost:5432/other",
		"postgres://app:pw12345@localhost:5432/orgagent",
	} {
		if got := run(u, ""); got != detail {
			t.Errorf("%s: detail = %q, want it unchanged", u, got)
		}
	}
	const long = "Zk4-qW8-pX2r"
	got := run("postgres://orgagent:"+long+"@localhost:5432/orgagent", " password "+long+" again "+long)
	if strings.Contains(got, long) || !strings.Contains(got, "user=orgagent database=orgagent") || strings.Count(got, maskSecret(long)) != 2 {
		t.Errorf("detail = %q, want the password masked twice and the names readable", got)
	}
	if got := run("postgres://orgagent:Pw345678@localhost:5432/orgagent", " Pw345678"); strings.Contains(got, "Pw345678") {
		t.Errorf("an 8-character password is not masked: %q", got)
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
