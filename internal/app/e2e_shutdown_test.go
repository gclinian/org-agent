package app_test

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/gclinian/org-agent/internal/adapters/llm/mockllm"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// blockingEmployee blocks every chat call that offers the calendar tool
// (the employee agent) until its context ends, like a model that hangs.
type blockingEmployee struct {
	*mockllm.Brain
	entered chan struct{}
}

func (b *blockingEmployee) Chat(ctx context.Context, req ports.ChatRequest) (*ports.ChatResponse, error) {
	for _, t := range req.Tools {
		if t.Name == "calendar_find_free_slots" {
			select {
			case b.entered <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}
	}
	return b.Brain.Chat(ctx, req)
}

// slowWebhook holds webhook requests that carry X-Test-Slow until the
// request ends, like a LINE voice webhook that transcribes for up to a
// minute.
type slowWebhook struct {
	ports.ChannelAdapter
	entered chan struct{}
}

func (s slowWebhook) ParseWebhook(r *http.Request) ([]domain.IncomingEvent, error) {
	if r.Header.Get("X-Test-Slow") != "" {
		s.entered <- struct{}{}
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	return s.ChannelAdapter.ParseWebhook(r)
}

// storedTask reads a task straight from the backend, also after the app
// released its storage.
func (h *harness) storedTask(id string) (status domain.TaskStatus, lease *time.Time) {
	h.t.Helper()
	if h.dbURL == "" {
		task := h.task(id)
		return task.Status, task.LeaseExpiresAt
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, h.dbURL)
	if err != nil {
		h.t.Fatalf("connect: %v", err)
	}
	defer conn.Close(ctx)
	if err := conn.QueryRow(ctx, `SELECT status, lease_expires_at FROM tasks WHERE id = $1`, id).Scan(&status, &lease); err != nil {
		h.t.Fatalf("read task: %v", err)
	}
	return status, lease
}

// TestShutdownFitsTheBudgetWithOpenRequests: SIGTERM arrives while mockcli
// long-polls the outbox, a voice webhook is still transcribing and the
// employee agent is drafting. Stop wakes the long-poll at once, cuts the
// slow webhook at the end of the HTTP drain, still gives the bus its drain
// time and the cleanup reserve, and returns within SHUTDOWN_TIMEOUT; the
// cancelled draft has released its lease, so another replica can take the
// task at once.
func TestShutdownFitsTheBudgetWithOpenRequests(t *testing.T) {
	onEachBackend(t, func(t *testing.T, backend string) {
		model := &blockingEmployee{Brain: mockllm.NewBrain(), entered: make(chan struct{}, 1)}
		slowEntered := make(chan struct{}, 1)
		h := newHarness(t, backend, withLLM(model), withWrapChannel(func(a ports.ChannelAdapter) ports.ChannelAdapter {
			if a.Type() != domain.ChannelMock {
				return a
			}
			return slowWebhook{ChannelAdapter: a, entered: slowEntered}
		}))

		h.say(boss, demoRequest)
		select {
		case <-model.entered:
		case <-time.After(stepTimeout):
			t.Fatalf("the employee agent never started\n%s", h.dump())
		}
		tasks := h.bossTasks()
		if len(tasks) != 1 {
			t.Fatalf("tasks = %d, want 1", len(tasks))
		}
		id := tasks[0].ID
		if status, lease := h.storedTask(id); status != domain.StatusInProgress || lease == nil {
			t.Fatalf("before shutdown: %s lease %v, want IN_PROGRESS under a lease", status, lease)
		}

		// An idle long-poll, as mockcli chat keeps open.
		var wg sync.WaitGroup
		pollDone := make(chan time.Time, 1)
		wg.Go(func() {
			resp, err := http.Get(h.url + "/mock/outbox?user_id=mock-nobody&after=1000000&wait=30")
			if err == nil {
				resp.Body.Close()
			}
			pollDone <- time.Now()
		})
		// A webhook that would hold the HTTP drain for its whole budget.
		wg.Go(func() {
			req, _ := http.NewRequest(http.MethodPost, h.url+"/webhooks/mock", nil)
			req.Header.Set("X-Test-Slow", "1")
			if resp, err := http.DefaultClient.Do(req); err == nil {
				resp.Body.Close()
			}
		})
		select {
		case <-slowEntered:
		case <-time.After(stepTimeout):
			t.Fatal("the slow webhook never arrived")
		}
		time.Sleep(100 * time.Millisecond) // let the long-poll start waiting

		const budget = 4 * time.Second
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		defer cancel()
		start := time.Now()
		err := h.app.Stop(ctx, h.server.Config)
		took := time.Since(start)
		t.Logf("Stop took %s: %v", took, err)
		if took > budget {
			t.Errorf("Stop took %s, more than its %s budget", took, budget)
		}
		// The HTTP drain (2/5 of the budget) was cut short by the slow
		// webhook, so Stop reports it; the bus and cleanup still ran.
		if err == nil {
			t.Error("Stop reported no error although a request had to be cut off")
		}
		select {
		case at := <-pollDone:
			if wait := at.Sub(start); wait > time.Second {
				t.Errorf("the outbox long-poll returned %s after shutdown began, want at once", wait)
			}
		case <-time.After(budget):
			t.Error("the outbox long-poll was not ended by the shutdown")
		}
		wg.Wait()

		status, lease := h.storedTask(id)
		if status != domain.StatusDispatched || lease != nil {
			t.Fatalf("after shutdown: %s lease %v, want DISPATCHED with the lease released", status, lease)
		}
	})
}
