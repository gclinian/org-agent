package storagetest

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/gclinian/org-agent/internal/adapters/storage/demodata"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

func turn(employeeID string, role domain.ChatRole, content string, at time.Time) domain.ConversationTurn {
	return domain.ConversationTurn{EmployeeID: employeeID, Role: role, Content: content, At: at}
}

func turnContents(turns []domain.ConversationTurn) []string {
	out := make([]string, len(turns))
	for i, t := range turns {
		out[i] = t.Content
	}
	return out
}

func runConversations(t *testing.T, factory Factory) {
	boss := demodata.EmpBoss
	t0 := Today.Add(-10 * time.Minute)
	recent := func(t *testing.T, b Backend, employeeID string, since time.Time, limit int) []domain.ConversationTurn {
		t.Helper()
		got, err := b.Conversations.RecentTurns(t.Context(), employeeID, since, limit)
		if err != nil {
			t.Fatalf("RecentTurns(%s, %v, %d): %v", employeeID, since, limit, err)
		}
		return got
	}
	expect := func(t *testing.T, got []domain.ConversationTurn, want ...string) {
		t.Helper()
		if c := turnContents(got); !slices.Equal(c, want) {
			t.Fatalf("turns = %q, want %q", c, want)
		}
	}
	appendTurns := func(t *testing.T, b Backend, turns ...domain.ConversationTurn) {
		t.Helper()
		if err := b.Conversations.AppendTurns(t.Context(), turns...); err != nil {
			t.Fatalf("AppendTurns: %v", err)
		}
	}

	t.Run("OrderLimitSince", func(t *testing.T) {
		b := factory(t)
		// The question and the request share a timestamp: insertion order
		// decides.
		appendTurns(t, b,
			turn(boss, domain.ChatRoleUser, "叫美玲查大安科技上季報價", t0),
			turn(boss, domain.ChatRoleAssistant, "「美玲」符合不只一位同仁，請問是要交給哪一位？", t0),
		)
		appendTurns(t, b, turn(boss, domain.ChatRoleUser, "張美玲", t0.Add(time.Minute)))

		all := recent(t, b, boss, time.Time{}, 0)
		expect(t, all, "叫美玲查大安科技上季報價", "「美玲」符合不只一位同仁，請問是要交給哪一位？", "張美玲")
		for i, tr := range all {
			if tr.EmployeeID != boss || tr.ID == 0 || (i > 0 && tr.ID <= all[i-1].ID) {
				t.Fatalf("turn %d = %+v: want the employee and increasing, non-zero IDs", i, tr)
			}
		}
		if all[0].Role != domain.ChatRoleUser || all[1].Role != domain.ChatRoleAssistant ||
			!sameTime(all[0].At, t0) || !sameTime(all[2].At, t0.Add(time.Minute)) {
			t.Fatalf("roles or times did not round-trip: %s", dump(all))
		}

		// Only the latest limit turns, still oldest first.
		expect(t, recent(t, b, boss, time.Time{}, 2), "「美玲」符合不只一位同仁，請問是要交給哪一位？", "張美玲")
		// since is inclusive.
		expect(t, recent(t, b, boss, t0.Add(time.Minute), 0), "張美玲")
		expect(t, recent(t, b, boss, t0.Add(time.Minute+time.Microsecond), 0))
		expect(t, recent(t, b, boss, t0, 10), "叫美玲查大安科技上季報價", "「美玲」符合不只一位同仁，請問是要交給哪一位？", "張美玲")
	})

	t.Run("OrderedByTimeThenInsertion", func(t *testing.T) {
		b := factory(t)
		appendTurns(t, b, turn(boss, domain.ChatRoleUser, "later", t0.Add(time.Minute)))
		appendTurns(t, b, turn(boss, domain.ChatRoleUser, "earlier", t0))
		expect(t, recent(t, b, boss, time.Time{}, 0), "earlier", "later")
		expect(t, recent(t, b, boss, time.Time{}, 1), "later")
	})

	t.Run("EmployeeIsolation", func(t *testing.T) {
		b := factory(t)
		appendTurns(t, b,
			turn(boss, domain.ChatRoleUser, "boss", t0),
			turn(demodata.EmpMeiling, domain.ChatRoleUser, "meiling", t0),
		)
		expect(t, recent(t, b, boss, time.Time{}, 0), "boss")
		expect(t, recent(t, b, demodata.EmpMeiling, time.Time{}, 0), "meiling")
		expect(t, recent(t, b, demodata.EmpAjie, time.Time{}, 0))
	})

	t.Run("ZeroTimeDefaultsToNow", func(t *testing.T) {
		b := factory(t)
		appendTurns(t, b, turn(boss, domain.ChatRoleUser, "沒有時間", time.Time{}))
		got := recent(t, b, boss, time.Time{}, 0)
		if len(got) != 1 || !sameTime(got[0].At, Today) {
			t.Fatalf("turn without time = %s, want it stamped %v", dump(got), Today)
		}
	})

	t.Run("Rejects", func(t *testing.T) {
		b := factory(t)
		err := b.Conversations.AppendTurns(t.Context(),
			turn(boss, domain.ChatRoleUser, "ok", t0),
			turn("emp-nobody", domain.ChatRoleUser, "unknown", t0),
		)
		expectErr(t, "AppendTurns(unknown employee)", err, ports.ErrNotFound)
		for _, role := range []domain.ChatRole{domain.ChatRoleSystem, domain.ChatRoleTool, ""} {
			if err := b.Conversations.AppendTurns(t.Context(), turn(boss, role, "x", t0)); err == nil {
				t.Errorf("AppendTurns accepted role %q", role)
			}
		}
		// A rejected batch stores nothing.
		expect(t, recent(t, b, boss, time.Time{}, 0))
		if err := b.Conversations.AppendTurns(t.Context()); err != nil {
			t.Fatalf("AppendTurns() = %v, want a no-op", err)
		}
	})

	t.Run("ConcurrentAppends", func(t *testing.T) {
		b := factory(t)
		var errs [raceWorkers]error
		race(raceWorkers, func(i int) {
			errs[i] = b.Conversations.AppendTurns(t.Context(),
				turn(boss, domain.ChatRoleUser, fmt.Sprintf("q%02d", i), t0),
				turn(boss, domain.ChatRoleAssistant, fmt.Sprintf("a%02d", i), t0),
			)
		})
		for i, err := range errs {
			if err != nil {
				t.Fatalf("worker %d: %v", i, err)
			}
		}
		got := recent(t, b, boss, time.Time{}, 0)
		if len(got) != 2*raceWorkers {
			t.Fatalf("%d turns, want %d", len(got), 2*raceWorkers)
		}
		// Each call's turns stay in order: every answer follows its question.
		pos := map[string]int{}
		for i, tr := range got {
			pos[tr.Content] = i
		}
		for i := range raceWorkers {
			if pos[fmt.Sprintf("a%02d", i)] < pos[fmt.Sprintf("q%02d", i)] {
				t.Fatalf("answer %d precedes its question: %q", i, turnContents(got))
			}
		}
	})

	t.Run("Purge", func(t *testing.T) {
		b := factory(t)
		cutoff := t0
		appendTurns(t, b,
			turn(boss, domain.ChatRoleUser, "old", cutoff.Add(-time.Hour)),
			turn(boss, domain.ChatRoleAssistant, "just before", cutoff.Add(-time.Microsecond)),
			turn(boss, domain.ChatRoleUser, "at cutoff", cutoff),
			turn(boss, domain.ChatRoleAssistant, "after", cutoff.Add(time.Minute)),
		)
		appendTurns(t, b,
			turn(demodata.EmpMeiling, domain.ChatRoleUser, "meiling old", cutoff.Add(-24*time.Hour)),
			turn(demodata.EmpMeiling, domain.ChatRoleUser, "meiling new", cutoff.Add(time.Second)),
		)
		if n, err := b.Conversations.Purge(t.Context(), cutoff.Add(-48*time.Hour)); err != nil || n != 0 {
			t.Fatalf("Purge(-48h) = %d, %v; want 0", n, err)
		}
		if n, err := b.Conversations.Purge(t.Context(), cutoff); err != nil || n != 3 {
			t.Fatalf("Purge(cutoff) = %d, %v; want 3", n, err)
		}
		// A turn exactly at the cutoff is kept.
		expect(t, recent(t, b, boss, time.Time{}, 0), "at cutoff", "after")
		expect(t, recent(t, b, demodata.EmpMeiling, time.Time{}, 0), "meiling new")
		if n, err := b.Conversations.Purge(t.Context(), cutoff); err != nil || n != 0 {
			t.Fatalf("second Purge(cutoff) = %d, %v; want 0", n, err)
		}
		// The log keeps working after a purge.
		appendTurns(t, b, turn(boss, domain.ChatRoleUser, "again", cutoff.Add(2*time.Minute)))
		expect(t, recent(t, b, boss, time.Time{}, 0), "at cutoff", "after", "again")
	})
}
