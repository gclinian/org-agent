package postgres

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"reflect"
	"slices"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/gclinian/org-agent/internal/adapters/storage/demodata"
	"github.com/gclinian/org-agent/internal/adapters/storage/storagetest"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
	"github.com/gclinian/org-agent/migrations"
)

// testDatabaseURL returns TEST_DATABASE_URL or skips the test.
func testDatabaseURL(t *testing.T) string {
	t.Helper()
	u := os.Getenv("TEST_DATABASE_URL")
	if u == "" {
		t.Skip("TEST_DATABASE_URL is not set; skipping PostgreSQL integration test " +
			"(e.g. TEST_DATABASE_URL='postgres://postgres:test@localhost:55432/postgres?sslmode=disable')")
	}
	return u
}

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// newSchemaPool creates a uniquely named, empty schema and returns a pool
// whose search_path is that schema. The schema is dropped when the test
// ends, so tests are isolated and may run in parallel.
func newSchemaPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	base := testDatabaseURL(t)
	ctx := context.Background()

	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	schema := "orgagent_test_" + hex.EncodeToString(suffix[:])

	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	defer admin.Close(ctx)
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatalf("create schema: %v", err)
	}

	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	q := u.Query()
	q.Set("search_path", schema) // unknown URL parameters become runtime parameters
	u.RawQuery = q.Encode()

	openCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	pool, err := Open(openCtx, Config{URL: u.String(), MaxConns: 8, Logger: quietLogger()})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		conn, err := pgx.Connect(ctx, base)
		if err != nil {
			t.Errorf("drop schema %s: %v", schema, err)
			return
		}
		defer conn.Close(ctx)
		if _, err := conn.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("drop schema %s: %v", schema, err)
		}
	})
	return pool
}

// newTestDB returns a pool on a fresh, migrated schema holding the demo
// dataset for storagetest.Today.
func newTestDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := newSchemaPool(t)
	ctx := context.Background()
	if err := Migrate(ctx, pool, quietLogger()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if err := SeedDemoData(ctx, pool, storagetest.Today); err != nil {
		t.Fatalf("SeedDemoData: %v", err)
	}
	return pool
}

type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

func TestConformance(t *testing.T) {
	testDatabaseURL(t)
	storagetest.Run(t, func(t *testing.T) storagetest.Backend {
		pool := newTestDB(t)
		clock := WithClock(fixedClock{storagetest.Today})
		crm := NewCRM(pool)
		return storagetest.Backend{
			Tasks:     NewTaskRepository(pool, clock),
			Employees: NewEmployeeRepository(pool),
			Inbox:     NewEventInbox(pool, clock),
			CRM:       crm,
			Calendar:  NewCalendar(pool, clock),
			SetEmployeeActive: func(ctx context.Context, id string, active bool) error {
				tag, err := pool.Exec(ctx, `UPDATE employees SET active = $2 WHERE id = $1`, id, active)
				if err == nil && tag.RowsAffected() == 0 {
					err = ports.ErrNotFound
				}
				return err
			},
			AddQuotes: crm.AddQuotes,
		}
	})
}

// assertDemoData checks that the database holds exactly the demo dataset
// of package demodata for today: employees, identities, quotations and seed
// meetings, field by field.
func assertDemoData(t *testing.T, pool *pgxpool.Pool, today time.Time) {
	t.Helper()
	ctx := context.Background()

	// Employees.
	ids, err := queryStrings(ctx, pool, `SELECT id FROM employees ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	wantEmps := demodata.Employees()
	var wantIDs []string
	for _, e := range wantEmps {
		wantIDs = append(wantIDs, e.ID)
	}
	slices.Sort(wantIDs)
	if !slices.Equal(ids, wantIDs) {
		t.Fatalf("employees = %v, want %v", ids, wantIDs)
	}
	emps := NewEmployeeRepository(pool)
	for _, want := range wantEmps {
		got, err := emps.Get(ctx, want.ID)
		if err != nil {
			t.Fatalf("Get(%s): %v", want.ID, err)
		}
		if !reflect.DeepEqual(*got, want) {
			t.Errorf("employee %s = %+v, want %+v", want.ID, *got, want)
		}
	}

	// Identities, in binding order.
	rows, err := pool.Query(ctx, `SELECT employee_id, channel_type, external_user_id FROM employee_identities ORDER BY binding_seq`)
	if err != nil {
		t.Fatal(err)
	}
	idents, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Identity, error) {
		var id domain.Identity
		err := row.Scan(&id.EmployeeID, &id.Channel, &id.ExternalUserID)
		return id, err
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := demodata.MockIdentities(); !slices.Equal(idents, want) {
		t.Errorf("identities = %v, want %v", idents, want)
	}

	// Quotations.
	quotes, err := NewCRM(pool).SearchQuotes(ctx, domain.QuoteQuery{})
	if err != nil {
		t.Fatal(err)
	}
	wantQuotes := demodata.Quotes(today)
	if len(quotes) != len(wantQuotes) {
		t.Fatalf("%d quotes, want %d", len(quotes), len(wantQuotes))
	}
	byID := map[string]domain.Quote{}
	for _, q := range quotes {
		byID[q.ID] = q
	}
	for _, want := range wantQuotes {
		got, ok := byID[want.ID]
		if !ok {
			t.Errorf("quote %s missing", want.ID)
			continue
		}
		if !got.QuoteDate.Equal(want.QuoteDate) || !got.ValidUntil.Equal(want.ValidUntil) {
			t.Errorf("quote %s dates = %v / %v, want %v / %v", want.ID, got.QuoteDate, got.ValidUntil, want.QuoteDate, want.ValidUntil)
		}
		got.QuoteDate, got.ValidUntil = want.QuoteDate, want.ValidUntil
		if !reflect.DeepEqual(got, want) {
			t.Errorf("quote %s =\n%+v\nwant\n%+v", want.ID, got, want)
		}
	}

	// Seed meetings.
	rows, err = pool.Query(ctx, `SELECT `+meetingColumns+` FROM mock_meetings WHERE source = 'seed'`)
	if err != nil {
		t.Fatal(err)
	}
	meetings, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Meeting, error) { return scanMeeting(row) })
	if err != nil {
		t.Fatal(err)
	}
	wantMeetings := demodata.Meetings(today)
	if len(meetings) != len(wantMeetings) {
		t.Fatalf("%d seed meetings, want %d", len(meetings), len(wantMeetings))
	}
	byMeeting := map[string]domain.Meeting{}
	for _, m := range meetings {
		byMeeting[m.ID] = m
	}
	for _, want := range wantMeetings {
		got, ok := byMeeting[want.ID]
		if !ok {
			t.Errorf("meeting %s missing", want.ID)
			continue
		}
		if !got.Start.Equal(want.Start) || !got.End.Equal(want.End) || got.CreatedAt.IsZero() {
			t.Errorf("meeting %s = %v–%v (created %v), want %v–%v", want.ID, got.Start, got.End, got.CreatedAt, want.Start, want.End)
		}
		got.Start, got.End, got.CreatedAt = want.Start, want.End, want.CreatedAt
		if !reflect.DeepEqual(got, want) {
			t.Errorf("meeting %s =\n%+v\nwant\n%+v", want.ID, got, want)
		}
	}
}

func queryStrings(ctx context.Context, pool *pgxpool.Pool, sql string, args ...any) ([]string, error) {
	rows, err := pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func TestSeedParityWithDemodata(t *testing.T) {
	t.Parallel()
	pool := newTestDB(t)
	assertDemoData(t, pool, storagetest.Today)
}

func TestDemoScenarioConsequences(t *testing.T) {
	t.Parallel()
	pool := newTestDB(t)
	ctx := context.Background()
	today := storagetest.Today

	quotes, err := NewCRM(pool).SearchQuotes(ctx, domain.QuoteQuery{
		Customer: "大安科技", From: demodata.LastQuarterStart(today), To: demodata.LastQuarterEnd(today),
	})
	if err != nil {
		t.Fatal(err)
	}
	var total int64
	var got []string
	for _, q := range quotes {
		got = append(got, q.ID)
		total += q.Total
	}
	if want := []string{demodata.QuoteDaan02, demodata.QuoteDaan01}; !slices.Equal(got, want) || total != 1449000 {
		t.Fatalf("大安科技 last quarter = %v total %d, want %v total 1449000", got, total, want)
	}

	cal := NewCalendar(pool)
	w1 := demodata.NextWeekStart(today)
	for _, c := range []struct {
		day                    time.Time
		from, to, wantS, wantE string
	}{
		{w1.AddDate(0, 0, 2), "13:00", "18:00", "14:00", "15:00"},
		{w1.AddDate(0, 0, 3), "09:00", "12:00", "10:00", "11:00"},
	} {
		from, to := demodata.At(c.day, c.from), demodata.At(c.day, c.to)
		ms, err := cal.ListMeetings(ctx, demodata.EmpXiaoming, from, to)
		if err != nil {
			t.Fatal(err)
		}
		slot, ok := firstFreeHour(ms, from, to)
		if !ok || !slot.Start.Equal(demodata.At(c.day, c.wantS)) || !slot.End.Equal(demodata.At(c.day, c.wantE)) {
			t.Errorf("%s %s–%s: first free hour = %v (%v), want %s–%s", c.day.Format("01-02"), c.from, c.to, slot, ok, c.wantS, c.wantE)
		}
	}
}

func firstFreeHour(meetings []domain.Meeting, from, to time.Time) (domain.TimeSlot, bool) {
	for s := from; !s.Add(time.Hour).After(to); s = s.Add(30 * time.Minute) {
		slot := domain.TimeSlot{Start: s, End: s.Add(time.Hour)}
		if !slices.ContainsFunc(meetings, func(m domain.Meeting) bool {
			return slot.Overlaps(domain.TimeSlot{Start: m.Start, End: m.End})
		}) {
			return slot, true
		}
	}
	return domain.TimeSlot{}, false
}

func TestSeedDemoDataIsRerunnableAndRebases(t *testing.T) {
	t.Parallel()
	pool := newTestDB(t)
	ctx := context.Background()
	loc := demodata.Location()

	// An agent-created meeting must survive every reseed.
	agentMeeting, created, err := NewCalendar(pool).CreateMeeting(ctx, domain.Meeting{
		OwnerID: demodata.EmpXiaoming, Title: "大安科技報價討論",
		Start:  demodata.At(demodata.NextWeekStart(storagetest.Today).AddDate(0, 0, 2), "14:00"),
		End:    demodata.At(demodata.NextWeekStart(storagetest.Today).AddDate(0, 0, 2), "15:00"),
		Source: domain.MeetingSourceAgent, IdempotencyKey: "task:keep:meeting", TaskID: "task-keep",
	})
	if err != nil || !created {
		t.Fatalf("CreateMeeting = %v, %v", created, err)
	}

	days := []time.Time{
		storagetest.Today, // re-run with the same day
		time.Date(2027, time.January, 3, 23, 30, 0, 0, loc), // a Sunday, before Q+5
		time.Date(2027, time.February, 3, 9, 0, 0, 0, loc),
		time.Date(2026, time.March, 31, 0, 5, 0, 0, loc), // last day of a quarter
		time.Date(2028, time.February, 29, 12, 0, 0, 0, loc),
		storagetest.Today, // and back
	}
	for _, day := range days {
		t.Run(day.Format(time.DateOnly), func(t *testing.T) {
			if err := SeedDemoData(ctx, pool, day); err != nil {
				t.Fatalf("SeedDemoData: %v", err)
			}
			assertDemoData(t, pool, day)
			got, err := NewCalendar(pool).ListMeetings(ctx, demodata.EmpXiaoming, agentMeeting.Start, agentMeeting.End)
			if err != nil {
				t.Fatal(err)
			}
			found := slices.ContainsFunc(got, func(m domain.Meeting) bool {
				return m.ID == agentMeeting.ID && m.Title == agentMeeting.Title && m.CreatedAt.Equal(agentMeeting.CreatedAt)
			})
			if !found {
				t.Fatalf("agent meeting lost after reseeding: %+v", got)
			}
		})
	}
}

func TestSeedDemoDataNeedsAReferenceDay(t *testing.T) {
	t.Parallel()
	pool := newTestDB(t)
	if err := SeedDemoData(context.Background(), pool, time.Time{}); err == nil {
		t.Fatal("SeedDemoData accepted a zero day")
	}
}

func TestMigrateIsIdempotent(t *testing.T) {
	t.Parallel()
	pool := newSchemaPool(t)
	ctx := context.Background()
	n, err := migrateFS(ctx, pool, migrations.FS, quietLogger())
	if err != nil || n != 2 {
		t.Fatalf("first migrate applied %d, %v; want 2", n, err)
	}
	n, err = migrateFS(ctx, pool, migrations.FS, quietLogger())
	if err != nil || n != 0 {
		t.Fatalf("second migrate applied %d, %v; want 0", n, err)
	}

	want, err := parseMigrations(migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := pool.Query(ctx, `SELECT version, name, checksum, applied_at FROM schema_migrations ORDER BY version`)
	if err != nil {
		t.Fatal(err)
	}
	type record struct {
		version        int
		name, checksum string
		appliedAt      time.Time
	}
	got, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (record, error) {
		var r record
		err := row.Scan(&r.version, &r.name, &r.checksum, &r.appliedAt)
		return r, err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("schema_migrations has %d rows, want %d", len(got), len(want))
	}
	for i, w := range want {
		if got[i].version != w.version || got[i].name != w.name || got[i].checksum != w.checksum || got[i].appliedAt.IsZero() {
			t.Errorf("schema_migrations[%d] = %+v, want %d %s %s", i, got[i], w.version, w.name, w.checksum)
		}
	}
}

func TestMigrateConcurrently(t *testing.T) {
	t.Parallel()
	pool := newSchemaPool(t)
	const replicas = 6 // below the pool size: each holds a connection while it waits for the lock
	var (
		wg      sync.WaitGroup
		applied [replicas]int
		errs    [replicas]error
	)
	start := make(chan struct{})
	for i := range replicas {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			applied[i], errs[i] = migrateFS(context.Background(), pool, migrations.FS, quietLogger())
		}()
	}
	close(start)
	wg.Wait()
	total := 0
	for i := range replicas {
		if errs[i] != nil {
			t.Fatalf("replica %d: %v", i, errs[i])
		}
		total += applied[i]
	}
	if total != 2 {
		t.Fatalf("replicas applied %d migrations in total, want 2", total)
	}
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM schema_migrations`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("schema_migrations rows = %d, %v", n, err)
	}
}

func TestMigrateDetectsChangedMigration(t *testing.T) {
	t.Parallel()
	pool := newSchemaPool(t)
	ctx := context.Background()
	if err := Migrate(ctx, pool, quietLogger()); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE schema_migrations SET checksum = 'tampered' WHERE version = 1`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, pool, quietLogger()); !errors.Is(err, ErrMigrationChanged) {
		t.Fatalf("Migrate = %v, want ErrMigrationChanged", err)
	}

	// The same through a changed file: nothing new may be applied either.
	if _, err := pool.Exec(ctx, `UPDATE schema_migrations SET checksum = $1 WHERE version = 1`,
		checksum(mustRead(t, migrations.FS, "0001_init.sql"))); err != nil {
		t.Fatal(err)
	}
	changed := copyFS(t, migrations.FS)
	changed["0002_seed_org.sql"] = &fstest.MapFile{Data: append(mustRead(t, migrations.FS, "0002_seed_org.sql"), "\n-- edited\n"...)}
	changed["0003_new.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE should_not_exist (id int);")}
	if _, err := migrateFS(ctx, pool, changed, quietLogger()); !errors.Is(err, ErrMigrationChanged) {
		t.Fatalf("migrateFS(changed) = %v, want ErrMigrationChanged", err)
	}
	if tableExists(t, pool, "should_not_exist") {
		t.Fatal("a pending migration was applied despite the checksum mismatch")
	}
}

func TestMigrateRollsBackAFailingMigration(t *testing.T) {
	t.Parallel()
	pool := newSchemaPool(t)
	ctx := context.Background()
	if err := Migrate(ctx, pool, quietLogger()); err != nil {
		t.Fatal(err)
	}
	broken := copyFS(t, migrations.FS)
	broken["0003_broken.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE half_done (id int);\nSELECT 1 / 0;")}
	if n, err := migrateFS(ctx, pool, broken, quietLogger()); err == nil || n != 0 {
		t.Fatalf("migrateFS(broken) = %d, %v; want an error", n, err)
	}
	if tableExists(t, pool, "half_done") {
		t.Fatal("failed migration left a table behind")
	}
	fixed := copyFS(t, migrations.FS)
	fixed["0003_fixed.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE half_done (id int);")}
	if n, err := migrateFS(ctx, pool, fixed, quietLogger()); err != nil || n != 1 {
		t.Fatalf("migrateFS(fixed) = %d, %v; want 1", n, err)
	}
	if !tableExists(t, pool, "half_done") {
		t.Fatal("fixed migration not applied")
	}
}

func mustRead(t *testing.T, fsys fs.FS, name string) []byte {
	t.Helper()
	data, err := fs.ReadFile(fsys, name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func copyFS(t *testing.T, fsys fs.FS) fstest.MapFS {
	t.Helper()
	files, err := fs.Glob(fsys, "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	out := fstest.MapFS{}
	for _, f := range files {
		out[f] = &fstest.MapFile{Data: mustRead(t, fsys, f)}
	}
	return out
}

func tableExists(t *testing.T, pool *pgxpool.Pool, name string) bool {
	t.Helper()
	var exists bool
	if err := pool.QueryRow(context.Background(), `SELECT to_regclass($1) IS NOT NULL`, name).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	return exists
}

func TestInboxPurge(t *testing.T) {
	t.Parallel()
	pool := newTestDB(t)
	ctx := context.Background()
	now := storagetest.Today
	old := NewEventInbox(pool, WithClock(fixedClock{now.Add(-48 * time.Hour)}))
	fresh := NewEventInbox(pool, WithClock(fixedClock{now}))

	for _, c := range []struct {
		inbox *EventInbox
		id    string
	}{{old, "evt-old-1"}, {old, "evt-old-2"}, {fresh, "evt-new"}} {
		if first, err := c.inbox.MarkSeen(ctx, domain.ChannelLINE, c.id); err != nil || !first {
			t.Fatalf("MarkSeen(%s) = %v, %v", c.id, first, err)
		}
	}
	if n, err := fresh.Purge(ctx, now.Add(-72*time.Hour)); err != nil || n != 0 {
		t.Fatalf("Purge(-72h) = %d, %v; want 0", n, err)
	}
	if n, err := fresh.Purge(ctx, now.Add(-24*time.Hour)); err != nil || n != 2 {
		t.Fatalf("Purge(-24h) = %d, %v; want 2", n, err)
	}
	if first, err := fresh.MarkSeen(ctx, domain.ChannelLINE, "evt-old-1"); err != nil || !first {
		t.Fatalf("purged event not accepted again: %v, %v", first, err)
	}
	if first, err := fresh.MarkSeen(ctx, domain.ChannelLINE, "evt-new"); err != nil || first {
		t.Fatalf("kept event accepted again: %v, %v", first, err)
	}
}

func TestPinger(t *testing.T) {
	t.Parallel()
	pool := newSchemaPool(t)
	if err := NewPinger(pool).Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := NewPinger(pool).Ping(ctx); err == nil {
		t.Fatal("Ping with a cancelled context succeeded")
	}
}

func TestTimesComeBackInUTC(t *testing.T) {
	t.Parallel()
	pool := newTestDB(t)
	ctx := context.Background()
	repo := NewTaskRepository(pool)
	lease := storagetest.Today.Add(time.Minute)
	task := &domain.Task{
		Title: "時區", AssignerID: demodata.EmpBoss, AssigneeID: demodata.EmpXiaoming,
		Status: domain.StatusInProgress, Attempt: 1, LeaseExpiresAt: &lease, CreatedAt: storagetest.Today,
	}
	if _, err := repo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	got, err := repo.Get(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for name, tm := range map[string]time.Time{"CreatedAt": got.CreatedAt, "UpdatedAt": got.UpdatedAt, "LeaseExpiresAt": *got.LeaseExpiresAt} {
		if tm.Location() != time.UTC {
			t.Errorf("%s in %v, want UTC", name, tm.Location())
		}
	}
	if !got.CreatedAt.Equal(storagetest.Today) || !got.UpdatedAt.Equal(storagetest.Today) || !got.LeaseExpiresAt.Equal(lease) {
		t.Errorf("times changed: %+v", got)
	}
	if got.Draft != nil || got.Result != nil || got.Feedback != nil || got.Transcript != nil {
		t.Errorf("absent documents did not come back empty: %+v", got)
	}
}

func TestCreateRejectsUnknownEmployee(t *testing.T) {
	t.Parallel()
	pool := newTestDB(t)
	_, err := NewTaskRepository(pool).Create(context.Background(), &domain.Task{
		Title: "x", AssignerID: demodata.EmpBoss, AssigneeID: "emp-nobody", CreatedAt: storagetest.Today,
	})
	if err == nil {
		t.Fatal("Create accepted an unknown assignee")
	}
}

func TestBindIdentityRace(t *testing.T) {
	t.Parallel()
	pool := newTestDB(t)
	repo := NewEmployeeRepository(pool)
	ctx := context.Background()
	emps := []string{demodata.EmpXiaoming, demodata.EmpXiaohua, demodata.EmpAjie, demodata.EmpMeiling}
	const workers = 8
	var wg sync.WaitGroup
	errs := make([]error, workers)
	start := make(chan struct{})
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs[i] = repo.BindIdentity(ctx, domain.Identity{
				EmployeeID: emps[i%len(emps)], Channel: domain.ChannelLINE, ExternalUserID: "U-contested",
			})
		}()
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d: %v", i, err)
		}
	}
	// Exactly one employee ends up owning the account.
	owners, err := queryStrings(ctx, pool,
		`SELECT employee_id FROM employee_identities WHERE channel_type = 'line'`)
	if err != nil || len(owners) != 1 {
		t.Fatalf("LINE bindings = %v, %v; want exactly one", owners, err)
	}
	e, err := repo.FindByIdentity(ctx, domain.ChannelLINE, "U-contested")
	if err != nil || e.ID != owners[0] {
		t.Fatalf("FindByIdentity = %v, %v; want %s", e, err, owners[0])
	}
}
