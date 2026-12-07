package postgres

import (
	"context"
	"errors"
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
	"github.com/gclinian/org-agent/internal/ports"
	"github.com/gclinian/org-agent/migrations"
)

// TestUpgradeFromVersion2 migrates a database that the first release
// (migrations 0001-0002) has been using: its tasks and inbound_events rows
// must keep working under migration 0003 and every later one.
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

	if n, err := migrateFS(ctx, pool, migrations.FS, quietLogger()); err != nil || n != 3 {
		t.Fatalf("upgrade applied %d, %v; want 3", n, err)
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

// TestUpgradeFromVersion3 migrates a database that the previous release
// (migrations 0001-0003) has been using: its tasks, inbox and conversation
// rows must keep working under migrations 0004 and later, and a replica still on that
// release (during a rolling deploy) must keep working on the new schema.
func TestUpgradeFromVersion3(t *testing.T) {
	t.Parallel()
	pool := newSchemaPool(t)
	ctx := context.Background()
	old := fstest.MapFS{}
	for _, f := range []string{"0001_init.sql", "0002_seed_org.sql", "0003_durable_inbox_and_conversations.sql"} {
		old[f] = &fstest.MapFile{Data: mustRead(t, migrations.FS, f)}
	}
	if n, err := migrateFS(ctx, pool, old, quietLogger()); err != nil || n != 3 {
		t.Fatalf("migrate to version 3 = %d, %v", n, err)
	}
	if err := SeedDemoData(ctx, pool, storagetest.Today); err != nil {
		t.Fatalf("SeedDemoData on version 3: %v", err)
	}

	// Rows exactly as the previous release wrote them.
	now := storagetest.Today
	failing := now.Add(-30 * time.Minute)
	if _, err := pool.Exec(ctx, `
		INSERT INTO tasks (id, title, assigner_id, assignee_id, status, revision, card_delivered_revision,
			report_delivered_at, closure_notified_at, delivery_failed_since, created_at, updated_at, closed_at)
		VALUES ('task-failing',  '送達失敗中', 'emp-boss', 'emp-xiaoming', 'WAITING_APPROVAL', 1, 0, NULL, NULL, $1, $2, $1, NULL),
		       ('task-closing',  '待通知',     'emp-boss', 'emp-xiaoming', 'COMPLETED',        1, 1, $1, NULL, NULL, $2, $2, $2),
		       ('task-notified', '已結案',     'emp-boss', 'emp-xiaoming', 'FAILED',           0, 0, $1, $1, NULL, $2, $2, $2)`,
		failing, now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO inbound_events (channel_type, event_id, received_at, payload, handed_out_at, deliveries)
		VALUES ('line', 'evt-pending', $1, '{"id":"evt-pending","channel":"line","kind":"text","text":"在途"}', $1, 2)`,
		now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO conversation_turns (employee_id, role, content, created_at) VALUES ('emp-boss', 'user', '升級前', $1)`,
		now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}

	if n, err := migrateFS(ctx, pool, migrations.FS, quietLogger()); err != nil || n != 2 {
		t.Fatalf("upgrade applied %d, %v; want 2", n, err)
	}

	// Existing failure runs count one failure; nothing is claimed.
	tasks := NewTaskRepository(pool)
	for id, want := range map[string]int{"task-failing": 1, "task-closing": 0, "task-notified": 0} {
		got, err := tasks.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.DeliveryFailures != want || (got.DeliveryFailures == 0) != (got.DeliveryFailedSince == nil) || got.ClosureClaimedUntil != nil {
			t.Errorf("%s after upgrade: %d failures since %v, claimed until %v; want %d failures",
				id, got.DeliveryFailures, got.DeliveryFailedSince, got.ClosureClaimedUntil, want)
		}
	}
	got, err := tasks.RecordDeliveryFailure(ctx, "task-failing", domain.StatusWaitingApproval, 1, now)
	if err != nil || got.DeliveryFailures != 2 || !got.DeliveryFailedSince.Equal(failing) {
		t.Fatalf("RecordDeliveryFailure after upgrade = %+v, %v; want the run of %v at 2 failures", got, err, failing)
	}
	claimed, err := tasks.ClaimClosure(ctx, "task-closing", now, time.Minute)
	if err != nil || claimed.ClosureClaimedUntil == nil || claimed.ReportDeliveredAt == nil {
		t.Fatalf("ClaimClosure after upgrade = %+v, %v", claimed, err)
	}
	if _, err := tasks.ClaimClosure(ctx, "task-notified", now, time.Minute); !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("ClaimClosure(notified) after upgrade = %v, want ErrConflict", err)
	}

	// A replica of the previous release sets and clears the failure run
	// alone; the new code repairs the count on the next failure.
	if _, err := pool.Exec(ctx, `UPDATE tasks SET delivery_failed_since = NULL WHERE id = 'task-failing'`); err != nil {
		t.Fatal(err)
	}
	if got, err := tasks.RecordDeliveryFailure(ctx, "task-failing", domain.StatusWaitingApproval, 1, now.Add(time.Minute)); err != nil || got.DeliveryFailures != 1 {
		t.Fatalf("RecordDeliveryFailure after an old replica cleared the run = %+v, %v; want 1 failure", got, err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tasks (id, title, assigner_id, assignee_id, status, revision, card_delivered_revision,
			delivery_failed_since, created_at, updated_at)
		VALUES ('task-old-replica', '舊版建立', 'emp-boss', 'emp-xiaoming', 'WAITING_APPROVAL', 1, 0, $1, $1, $1)`, now); err != nil {
		t.Fatalf("insert of the previous release fails after the upgrade: %v", err)
	}
	if got, err := tasks.RecordDeliveryFailure(ctx, "task-old-replica", domain.StatusWaitingApproval, 1, now.Add(time.Minute)); err != nil || got.DeliveryFailures != 1 {
		t.Fatalf("RecordDeliveryFailure on a row of the previous release = %+v, %v; want 1 failure", got, err)
	}

	// The inbox and the conversation log keep their rows and gain the new
	// operations.
	inbox := NewEventInbox(pool)
	if proceed, err := inbox.StartProcessing(ctx, domain.ChannelLINE, "evt-pending", 2, now, time.Minute); err != nil || !proceed {
		t.Fatalf("StartProcessing after upgrade = %v, %v", proceed, err)
	}
	entries, err := inbox.ClaimStale(ctx, now.Add(time.Hour), time.Minute, 0)
	if err != nil || len(entries) != 1 || entries[0].Deliveries != 3 || entries[0].Event.Text != "在途" {
		t.Fatalf("ClaimStale after upgrade = %+v, %v", entries, err)
	}
	if err := inbox.Release(ctx, domain.ChannelLINE, "evt-pending"); err != nil {
		t.Fatalf("Release after upgrade: %v", err)
	}
	conversations := NewConversationRepository(pool)
	if n, err := conversations.Purge(ctx, now); err != nil || n != 1 {
		t.Fatalf("Purge of conversation turns after upgrade = %d, %v; want 1", n, err)
	}

	// The demo reseed leaves tasks alone and still works on the new schema.
	if err := SeedDemoData(ctx, pool, storagetest.Today.AddDate(0, 0, 1)); err != nil {
		t.Fatalf("SeedDemoData after upgrade: %v", err)
	}
	if got, err := tasks.Get(ctx, "task-closing"); err != nil || got.ClosureClaimedUntil == nil {
		t.Fatalf("reseeding touched the tasks: %+v, %v", got, err)
	}
}

// TestUpgradeFromVersion4 migrates a database that the previous release
// (migrations 0001-0004) has been using: its inbox rows in every state carry
// no start mark, which must read as "no copy started", and a replica still
// on that release (during a rolling deploy) must keep working on the new
// schema next to the new code.
func TestUpgradeFromVersion4(t *testing.T) {
	t.Parallel()
	pool := newSchemaPool(t)
	ctx := context.Background()
	old := fstest.MapFS{}
	for _, f := range []string{"0001_init.sql", "0002_seed_org.sql", "0003_durable_inbox_and_conversations.sql",
		"0004_delivery_attempts_and_closure_claim.sql"} {
		old[f] = &fstest.MapFile{Data: mustRead(t, migrations.FS, f)}
	}
	if n, err := migrateFS(ctx, pool, old, quietLogger()); err != nil || n != 4 {
		t.Fatalf("migrate to version 4 = %d, %v", n, err)
	}

	// Inbox rows exactly as the previous release wrote them: never started
	// (handed out at receipt), started by an old worker (handed out again
	// later, with a later copy number), and processed.
	now := storagetest.Today
	const payload = `{"id":"%s","channel":"line","kind":"text","text":"在途"}`
	insert := func(id string, received, handedOut time.Time, deliveries int, processed *time.Time) {
		t.Helper()
		if _, err := pool.Exec(ctx, `
			INSERT INTO inbound_events (channel_type, event_id, received_at, payload, handed_out_at, deliveries, processed_at)
			VALUES ('line', $1, $2, $3, $4, $5, $6)`,
			id, received, fmt.Sprintf(payload, id), handedOut, deliveries, processed); err != nil {
			t.Fatal(err)
		}
	}
	insert("evt-new", now.Add(-time.Minute), now.Add(-time.Minute), 1, nil)
	insert("evt-old-handout", now.Add(-time.Hour), now.Add(-10*time.Minute), 3, nil)
	insert("evt-done", now.Add(-time.Hour), now.Add(-time.Hour), 1, ptrTo(now.Add(-50*time.Minute)))

	if n, err := migrateFS(ctx, pool, migrations.FS, quietLogger()); err != nil || n != 1 {
		t.Fatalf("upgrade applied %d, %v; want 1", n, err)
	}

	inbox := NewEventInbox(pool)
	const busy = 4 * time.Minute
	start := func(id string, delivery int, at time.Time, want bool) {
		t.Helper()
		proceed, err := inbox.StartProcessing(ctx, domain.ChannelLINE, id, delivery, at, busy)
		if err != nil || proceed != want {
			t.Fatalf("StartProcessing(%s, %d, %v) = %v, %v; want %v", id, delivery, at, proceed, err, want)
		}
	}
	// Nobody started on the unprocessed rows: any copy proceeds, even one
	// older than the latest hand-out, and then holds the event.
	start("evt-new", 1, now, true)
	start("evt-new", 2, now.Add(time.Second), false)
	start("evt-old-handout", 2, now, true)
	start("evt-old-handout", 3, now.Add(time.Second), false)
	// The processed row refuses every copy.
	start("evt-done", 1, now, false)
	// The started copy can give up and the event is claimable at once.
	if err := inbox.StopProcessing(ctx, domain.ChannelLINE, "evt-new", 1); err != nil {
		t.Fatal(err)
	}
	entries, err := inbox.ClaimStale(ctx, now.Add(time.Second), 5*time.Minute, 0)
	if err != nil || len(entries) != 1 || entries[0].Event.ID != "evt-new" || entries[0].Deliveries != 2 {
		t.Fatalf("ClaimStale after a stop = %+v, %v; want evt-new at delivery 2", entries, err)
	}

	// A replica of the previous release keeps writing rows without a start
	// mark and stamping hand-outs alone; the new code reads them as not
	// started.
	if _, err := pool.Exec(ctx, `
		INSERT INTO inbound_events (channel_type, event_id, received_at, payload, handed_out_at, deliveries)
		VALUES ('line', 'evt-rolling', $1, $2, $1, 1)`, now, fmt.Sprintf(payload, "evt-rolling")); err != nil {
		t.Fatalf("insert of the previous release fails after the upgrade: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE inbound_events SET handed_out_at = $3
		WHERE channel_type = 'line' AND event_id = $1 AND processed_at IS NULL AND deliveries = $2`,
		"evt-rolling", 1, now.Add(time.Second)); err != nil {
		t.Fatalf("StartProcessing of the previous release fails after the upgrade: %v", err)
	}
	start("evt-rolling", 1, now.Add(2*time.Second), true)
	if err := inbox.MarkProcessed(ctx, domain.ChannelLINE, "evt-rolling", now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	start("evt-rolling", 1, now.Add(4*time.Second), false)
}

func ptrTo[T any](v T) *T { return &v }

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
