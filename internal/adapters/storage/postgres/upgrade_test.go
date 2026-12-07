package postgres

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/gclinian/org-agent/internal/adapters/storage/demodata"
	"github.com/gclinian/org-agent/internal/adapters/storage/storagetest"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/migrations"
)

// TestUpgradeFromVersion2 migrates a database that the previous release
// (migrations 0001-0002) has been using: its tasks and inbound_events rows
// must keep working under migration 0003.
func TestUpgradeFromVersion2(t *testing.T) {
	t.Parallel()
	pool := newSchemaPool(t)
	ctx := context.Background()
	old := fstest.MapFS{}
	for _, f := range []string{"0001_init.sql", "0002_seed_org.sql"} {
		old[f] = &fstest.MapFile{Data: mustRead(t, migrations.FS, f)}
	}
	if n, err := migrateFS(ctx, pool, old, quietLogger()); err != nil || n != 2 {
		t.Fatalf("migrate to version 2 = %d, %v", n, err)
	}

	// Rows exactly as the previous release wrote them.
	now := storagetest.Today
	notified := now.Add(-time.Hour)
	if _, err := pool.Exec(ctx, `
		INSERT INTO tasks (id, title, assigner_id, assignee_id, status, revision, card_delivered_revision,
			closure_notified_at, created_at, updated_at, closed_at)
		VALUES ('task-notified', '已結案', 'emp-boss', 'emp-xiaoming', 'COMPLETED', 1, 1, $1, $2, $2, $2),
		       ('task-pending',  '待通知', 'emp-boss', 'emp-xiaoming', 'FAILED',    0, 0, NULL, $2, $2, $2)`,
		notified, now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO inbound_events (channel_type, event_id, received_at) VALUES ('line', 'evt-old', $1)`,
		now.Add(-3*time.Hour)); err != nil {
		t.Fatal(err)
	}

	if n, err := migrateFS(ctx, pool, migrations.FS, quietLogger()); err != nil || n != 1 {
		t.Fatalf("upgrade applied %d, %v; want 1", n, err)
	}

	// Tasks: the closing report of a notified task counts as delivered.
	tasks := NewTaskRepository(pool)
	got, err := tasks.Get(ctx, "task-notified")
	if err != nil {
		t.Fatal(err)
	}
	if got.ReportDeliveredAt == nil || !got.ReportDeliveredAt.Equal(notified) || got.DeliveryFailedSince != nil {
		t.Fatalf("notified task after upgrade: report %v, failing since %v", got.ReportDeliveredAt, got.DeliveryFailedSince)
	}
	pending, err := tasks.Get(ctx, "task-pending")
	if err != nil {
		t.Fatal(err)
	}
	if pending.ReportDeliveredAt != nil || pending.ClosureNotifiedAt != nil {
		t.Fatalf("pending task after upgrade: %+v", pending)
	}

	// Inbound events: handled by the previous release, so never claimed,
	// still de-duplicating, and purgeable.
	var processed bool
	if err := pool.QueryRow(ctx, `SELECT processed_at = received_at AND handed_out_at = received_at AND deliveries = 1
		FROM inbound_events WHERE event_id = 'evt-old'`).Scan(&processed); err != nil || !processed {
		t.Fatalf("old inbound event not marked processed by the migration: %v, %v", processed, err)
	}
	inbox := NewEventInbox(pool)
	if claimed, err := inbox.ClaimStale(ctx, now.Add(24*time.Hour), time.Minute, 0); err != nil || len(claimed) != 0 {
		t.Fatalf("ClaimStale after upgrade = %v, %v; want nothing", claimed, err)
	}
	if first, err := inbox.Record(ctx, domain.IncomingEvent{ID: "evt-old", Channel: domain.ChannelLINE, Kind: domain.EventText}, now); err != nil || first {
		t.Fatalf("redelivery of an old event = %v, %v; want a duplicate", first, err)
	}

	// A replica still on the previous release keeps inserting payload-less
	// rows during a rolling deploy: they must be accepted, never claimed,
	// and purged like processed rows.
	if _, err := pool.Exec(ctx, `INSERT INTO inbound_events (channel_type, event_id, received_at) VALUES ('line', 'evt-rolling', $1)`,
		now.Add(-time.Minute)); err != nil {
		t.Fatalf("insert of the previous release fails after the upgrade: %v", err)
	}
	if claimed, err := inbox.ClaimStale(ctx, now.Add(24*time.Hour), time.Minute, 0); err != nil || len(claimed) != 0 {
		t.Fatalf("ClaimStale handed out a payload-less row: %v, %v", claimed, err)
	}
	if n, err := inbox.Purge(ctx, now); err != nil || n != 2 {
		t.Fatalf("Purge after upgrade = %d, %v; want 2", n, err)
	}

	// And the new code works on the upgraded schema.
	if first, err := inbox.Record(ctx, domain.IncomingEvent{ID: "evt-new", Channel: domain.ChannelLINE, Kind: domain.EventText}, now); err != nil || !first {
		t.Fatalf("Record after upgrade = %v, %v", first, err)
	}
	if err := NewConversationRepository(pool).AppendTurns(ctx, domain.ConversationTurn{
		EmployeeID: demodata.EmpBoss, Role: domain.ChatRoleUser, Content: "升級後的第一句", At: now,
	}); err != nil {
		t.Fatalf("AppendTurns after upgrade: %v", err)
	}
}

// TestSeedInOtherTimeZones: the SQL seed computes its dates in the time zone
// of the reference day it is given and equals the Go fixtures there.
func TestSeedInOtherTimeZones(t *testing.T) {
	t.Parallel()
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("tz database unavailable: %v", err)
	}
	days := []time.Time{
		time.Date(2026, time.December, 8, 22, 0, 0, 0, time.UTC),                      // already Dec 9 in Taipei
		time.Date(2026, time.December, 7, 21, 0, 0, 0, newYork),                       // winter time
		time.Date(2027, time.March, 9, 8, 0, 0, 0, newYork),                           // the week DST starts
		time.Date(2026, time.July, 1, 12, 0, 0, 0, newYork),                           // summer time, first day of a quarter
		time.Date(2026, time.December, 8, 1, 0, 0, 0, time.FixedZone("NST", -12600)),  // fixed −03:30
		time.Date(2026, time.December, 8, 10, 0, 0, 0, time.FixedZone("CST", 8*3600)), // demodata's fallback zone
	}
	pool := newTestDB(t)
	for _, day := range days {
		t.Run(fmt.Sprintf("%s_%s", day.Location(), day.Format("2006-01-02T15")), func(t *testing.T) {
			if err := SeedDemoData(context.Background(), pool, day); err != nil {
				t.Fatalf("SeedDemoData: %v", err)
			}
			assertDemoData(t, pool, day)
		})
	}
}

// TestReseedFromSeveralReplicas runs the periodic reseed from three
// replicas (separate pools) at once, for alternating days, while agents keep
// creating meetings: no error, no deadlock, no duplicate rows.
func TestReseedFromSeveralReplicas(t *testing.T) {
	t.Parallel()
	pool := newTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cfg := pool.Config()
	replicas := []*pgxpool.Pool{pool}
	for range 2 {
		p, err := Open(ctx, Config{URL: cfg.ConnString(), MaxConns: 4, Logger: quietLogger()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		replicas = append(replicas, p)
	}
	days := []time.Time{storagetest.Today, storagetest.Today.AddDate(0, 0, 7), time.Date(2027, time.January, 5, 9, 0, 0, 0, storagetest.Today.Location())}

	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for r, p := range replicas {
		wg.Go(func() {
			for i := range 8 {
				if err := SeedDemoData(ctx, p, days[(r+i)%len(days)]); err != nil {
					errs <- fmt.Errorf("replica %d: %w", r, err)
					return
				}
			}
		})
		wg.Go(func() {
			cal := NewCalendar(p)
			for i := range 20 {
				start := storagetest.Today.Add(time.Duration(r*100+i) * time.Minute)
				if _, _, err := cal.CreateMeeting(ctx, domain.Meeting{
					OwnerID: demodata.EmpXiaohua, Title: "agent", Start: start, End: start.Add(time.Minute),
					IdempotencyKey: fmt.Sprintf("replica-%d-%d", r, i),
				}); err != nil {
					errs <- fmt.Errorf("replica %d CreateMeeting: %w", r, err)
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if t.Failed() {
		return
	}
	if err := SeedDemoData(ctx, pool, storagetest.Today); err != nil {
		t.Fatal(err)
	}
	assertDemoData(t, pool, storagetest.Today)
	var agents int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM mock_meetings WHERE source = 'agent'`).Scan(&agents); err != nil || agents != 60 {
		t.Fatalf("agent meetings = %d, %v; want 60", agents, err)
	}
}

// TestClaimStaleUsesThePendingIndex guards the partial index of migration
// 0003: the claim scan must be able to use it instead of the whole table.
func TestClaimStaleUsesThePendingIndex(t *testing.T) {
	t.Parallel()
	pool := newTestDB(t)
	ctx := context.Background()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(ctx, `EXPLAIN
		SELECT channel_type, event_id FROM inbound_events
		WHERE processed_at IS NULL AND payload IS NOT NULL AND handed_out_at <= now()
		ORDER BY handed_out_at, received_at LIMIT 10 FOR UPDATE SKIP LOCKED`)
	if err != nil {
		t.Fatal(err)
	}
	var plan []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(plan, func(l string) bool { return strings.Contains(l, "inbound_events_pending_idx") }) {
		t.Fatalf("claim scan does not use inbound_events_pending_idx:\n%s", strings.Join(plan, "\n"))
	}
}
