package postgres

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/gclinian/org-agent/migrations"
)

func TestChecksumIsStableSHA256(t *testing.T) {
	// SHA-256 of the empty input and of "abc" (FIPS 180-2 test vectors).
	if got := checksum(nil); got != "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" {
		t.Fatalf("checksum(empty) = %s", got)
	}
	if got := checksum([]byte("abc")); got != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatalf("checksum(abc) = %s", got)
	}
}

func TestParseMigrations(t *testing.T) {
	fsys := fstest.MapFS{
		"0010_later.sql":     {Data: []byte("SELECT 10;")},
		"0002_second.sql":    {Data: []byte("SELECT 2;")},
		"0001_first.sql":     {Data: []byte("SELECT 1;")},
		"R__demo_data.sql":   {Data: []byte("SELECT 'seed';")},
		"embed.go":           {Data: []byte("package migrations")},
		"notes/0003_x.sql":   {Data: []byte("not at the root")},
		"0004_readme.sql.md": {Data: []byte("not sql")},
	}
	got, err := parseMigrations(fsys)
	if err != nil {
		t.Fatalf("parseMigrations: %v", err)
	}
	want := []struct {
		version    int
		name, file string
	}{{1, "first", "0001_first.sql"}, {2, "second", "0002_second.sql"}, {10, "later", "0010_later.sql"}}
	if len(got) != len(want) {
		t.Fatalf("got %d migrations, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		m := got[i]
		if m.version != w.version || m.name != w.name || m.file != w.file {
			t.Errorf("migration %d = %d %q %q, want %d %q %q", i, m.version, m.name, m.file, w.version, w.name, w.file)
		}
		if m.sql != string(fsys[w.file].Data) || m.checksum != checksum(fsys[w.file].Data) {
			t.Errorf("migration %s: content or checksum not taken from the file", m.file)
		}
	}
}

func TestParseMigrationsRejectsBadNames(t *testing.T) {
	cases := map[string]fstest.MapFS{
		"no version":        {"init.sql": {}},
		"short version":     {"001_init.sql": {}},
		"upper case":        {"0001_Init.sql": {}},
		"zero version":      {"0000_init.sql": {}},
		"duplicate version": {"0001_a.sql": {}, "0001_b.sql": {}},
		"bad repeatable":    {"R_demo.sql": {}},
	}
	for name, fsys := range cases {
		t.Run(name, func(t *testing.T) {
			if got, err := parseMigrations(fsys); err == nil {
				t.Fatalf("parseMigrations accepted %v: %+v", keys(fsys), got)
			}
		})
	}
}

func keys(m fstest.MapFS) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestEmbeddedMigrations(t *testing.T) {
	got, err := parseMigrations(migrations.FS)
	if err != nil {
		t.Fatalf("parseMigrations(embedded): %v", err)
	}
	if len(got) < 2 || got[0].file != "0001_init.sql" || got[1].file != "0002_seed_org.sql" {
		t.Fatalf("embedded migrations = %+v", got)
	}
	for i, m := range got {
		if m.version != i+1 {
			t.Errorf("migration versions are not contiguous: %s at position %d", m.file, i)
		}
	}
	seed, err := fs.ReadFile(migrations.FS, migrations.DemoSeedFile)
	if err != nil {
		t.Fatalf("demo seed: %v", err)
	}
	if !bytes.Contains(seed, []byte("current_setting('org_agent.seed_today')")) {
		t.Fatal("demo seed does not read its reference day from org_agent.seed_today")
	}
}

func TestSeedDayUsesTheTimesOwnLocation(t *testing.T) {
	taipei := time.FixedZone("CST", 8*3600)
	// 2026-12-08 01:00 in Taipei is still 2026-12-07 in UTC.
	at := time.Date(2026, 12, 8, 1, 0, 0, 0, taipei)
	if got := seedDay(at); got != "2026-12-08" {
		t.Fatalf("seedDay(Taipei) = %s, want 2026-12-08", got)
	}
	if got := seedDay(at.UTC()); got != "2026-12-07" {
		t.Fatalf("seedDay(UTC) = %s, want 2026-12-07", got)
	}
}

func TestSeedTimeZone(t *testing.T) {
	day := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("tz database unavailable: %v", err)
	}
	taipei, err := time.LoadLocation("Asia/Taipei")
	if err != nil {
		t.Skipf("tz database unavailable: %v", err)
	}
	for _, c := range []struct {
		loc  *time.Location
		want string
	}{
		{time.UTC, "UTC"},
		{taipei, "Asia/Taipei"},
		{newYork, "America/New_York"},
		// A fixed zone whose name PostgreSQL would misread (CST is US
		// Central there) becomes an unambiguous POSIX offset.
		{time.FixedZone("CST", 8*3600), "<+0800>-08:00"},
		{time.FixedZone("NST", -(3*3600 + 30*60)), "<-0330>+03:30"},
		{time.FixedZone("", 0), "<+0000>-00:00"},
	} {
		got, err := seedTimeZone(c.loc, day)
		if err != nil || got != c.want {
			t.Errorf("seedTimeZone(%v) = %q, %v; want %q", c.loc, got, err, c.want)
		}
	}

	// A zone with daylight saving time and no usable name cannot be passed on.
	unnamed, err := time.LoadLocationFromTZData("Local", mustTZData(t, "America/New_York"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := seedTimeZone(unnamed, day); err == nil {
		t.Fatalf("seedTimeZone(unnamed DST zone) = %q, want an error", got)
	}
}

// mustTZData reads a zone file of the Go tz database.
func mustTZData(t *testing.T, name string) []byte {
	t.Helper()
	for _, dir := range []string{"/usr/share/zoneinfo/", "/usr/lib/zoneinfo/", "/etc/zoneinfo/"} {
		if data, err := os.ReadFile(dir + name); err == nil {
			return data
		}
	}
	t.Skipf("zone file %s not found", name)
	return nil
}

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestOpenGivesUpWhenContextExpires(t *testing.T) {
	// Port 1 on the loopback interface refuses connections immediately; no
	// real network is involved.
	const url = "postgres://app:s3cr3t-pw@127.0.0.1:1/orgagent?sslmode=disable"
	cases := []struct {
		name string
		ctx  func() (context.Context, context.CancelFunc)
		cfg  Config
	}{
		{
			name: "ContextDeadline",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 700*time.Millisecond)
			},
			cfg: Config{URL: url, DialTimeout: 200 * time.Millisecond},
		},
		{
			name: "ConnectTimeout",
			ctx:  func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
			cfg:  Config{URL: url, DialTimeout: 200 * time.Millisecond, ConnectTimeout: 700 * time.Millisecond},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var logs syncBuffer
			c.cfg.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			ctx, cancel := c.ctx()
			defer cancel()
			start := time.Now()
			pool, err := Open(ctx, c.cfg)
			if err == nil {
				pool.Close()
				t.Fatal("Open succeeded against a closed port")
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Open error = %v, want it to wrap context.DeadlineExceeded", err)
			}
			if elapsed := time.Since(start); elapsed > 10*time.Second {
				t.Fatalf("Open took %v to give up", elapsed)
			}
			if !strings.Contains(logs.String(), "retrying") {
				t.Errorf("no retry was logged:\n%s", logs.String())
			}
			for _, out := range []string{err.Error(), logs.String()} {
				if strings.Contains(out, "s3cr3t-pw") {
					t.Fatalf("password leaked: %s", out)
				}
			}
		})
	}
}

func TestOpenRejectsMalformedURL(t *testing.T) {
	_, err := Open(context.Background(), Config{URL: "postgres://app:pw@%zz/db"})
	if err == nil {
		t.Fatal("Open accepted a malformed URL")
	}
	if strings.Contains(err.Error(), ":pw@") {
		t.Fatalf("password leaked: %v", err)
	}
}
