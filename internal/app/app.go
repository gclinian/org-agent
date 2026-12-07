// Package app is the composition root: it turns a Config into a fully wired
// service. It is the only package (besides cmd/) that knows which concrete
// adapter implements which port.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/gclinian/org-agent/internal/adapters/bus"
	"github.com/gclinian/org-agent/internal/adapters/channel"
	"github.com/gclinian/org-agent/internal/adapters/channel/line"
	"github.com/gclinian/org-agent/internal/adapters/channel/mock"
	"github.com/gclinian/org-agent/internal/adapters/httpapi"
	"github.com/gclinian/org-agent/internal/adapters/llm"
	"github.com/gclinian/org-agent/internal/adapters/llm/mockllm"
	"github.com/gclinian/org-agent/internal/adapters/storage/demodata"
	"github.com/gclinian/org-agent/internal/adapters/storage/memory"
	"github.com/gclinian/org-agent/internal/adapters/storage/postgres"
	"github.com/gclinian/org-agent/internal/adapters/tools"
	"github.com/gclinian/org-agent/internal/agent"
	"github.com/gclinian/org-agent/internal/config"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
	"github.com/gclinian/org-agent/internal/service"
)

// MockOutboxRoute is where the mock channel's outbox is served when the mock
// channel is enabled.
const MockOutboxRoute = "GET /mock/outbox"

// Options are the inputs of New.
type Options struct {
	Config config.Config
	Logger *slog.Logger

	// Clock and LLM replace the real clock and model. They exist for tests;
	// production leaves them nil.
	Clock ports.Clock
	LLM   ports.LLMProvider

	// WrapBus and WrapChannel let tests interpose on the event bus the
	// orchestrator publishes to and on every channel adapter (to lose a
	// message or fail a delivery on purpose). The orchestrator still
	// subscribes to the real bus. Production leaves them nil.
	WrapBus     func(ports.EventBus) ports.EventBus
	WrapChannel func(ports.ChannelAdapter) ports.ChannelAdapter
}

// App is the wired service. Create it with New, then Start it, serve
// Handler, and finally call Shutdown.
type App struct {
	// Handler is the HTTP surface: webhooks, probes and debug routes.
	Handler *httpapi.Handler
	// Orchestrator is exposed for tests and tools.
	Orchestrator *service.Orchestrator
	// MockChannel is the mock adapter, or nil when it is disabled.
	MockChannel *mock.Adapter
	// Tasks, Employees, CRM and Calendar give tests and tools access to
	// persisted state.
	Tasks     ports.TaskRepository
	Employees ports.EmployeeRepository
	CRM       ports.CRMGateway
	Calendar  ports.CalendarGateway

	cfg   config.Config
	log   *slog.Logger
	bus   *bus.InProcess
	pool  *pgxpool.Pool // nil with the memory driver
	clock ports.Clock
	// demo keeps the demo dataset on the current local day; nil when demo
	// data is not seeded (PostgreSQL with SEED_DEMO_DATA=false).
	demo *demoRefresher

	bgCancel context.CancelFunc
	bgDone   sync.WaitGroup
}

// storage is the set of persistence ports plus how to release them.
type storage struct {
	tasks     ports.TaskRepository
	employees ports.EmployeeRepository
	inbox     ports.EventInbox
	convos    ports.ConversationRepository
	crm       ports.CRMGateway
	calendar  ports.CalendarGateway
	pinger    ports.Pinger
	pool      *pgxpool.Pool

	// reseed moves the demo dataset to another reference day; nil when demo
	// data is not managed. seededFor is the day it was last seeded for.
	reseed    func(ctx context.Context, today time.Time) error
	seededFor time.Time
}

// New builds every component. For PostgreSQL it also applies migrations and,
// when enabled, refreshes the demo data and binds the demo identities.
// Nothing is listening or processing yet when New returns.
func New(ctx context.Context, opts Options) (*App, error) {
	cfg := opts.Config
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	clock := opts.Clock
	if clock == nil {
		clock = ports.SystemClock{Location: cfg.Location}
	}

	st, err := openStorage(ctx, cfg, clock, log)
	if err != nil {
		return nil, err
	}
	// From here on, release the pool if wiring fails.
	ok := false
	defer func() {
		if !ok && st.pool != nil {
			st.pool.Close()
		}
	}()

	if err := bindDemoIdentities(ctx, cfg.Seed, st.employees, log); err != nil {
		return nil, err
	}

	model := opts.LLM
	if model == nil {
		if model, err = newLLM(cfg.LLM, log); err != nil {
			return nil, err
		}
	}

	logVoiceSetup(log, cfg.LLM, model)

	channels, mockAdapter, err := newChannels(cfg, model, st.employees, clock, opts.WrapChannel, log)
	if err != nil {
		return nil, err
	}

	toolRegistry, err := tools.NewRegistry(tools.Builtin(st.crm, st.calendar, clock, cfg.Location)...)
	if err != nil {
		return nil, fmt.Errorf("register tools: %w", err)
	}

	supervisor, err := agent.NewSupervisor(agent.SupervisorConfig{
		LLM: model, Location: cfg.Location, Logger: log,
	})
	if err != nil {
		return nil, fmt.Errorf("supervisor agent: %w", err)
	}
	employee, err := agent.NewEmployee(agent.EmployeeConfig{
		LLM: model, Tools: toolRegistry, Location: cfg.Location,
		Logger: log, MaxSteps: cfg.Workflow.AgentMaxSteps,
	})
	if err != nil {
		return nil, fmt.Errorf("employee agent: %w", err)
	}

	eventBus := bus.NewInProcess(bus.Config{
		Workers:        cfg.Bus.Workers,
		QueueSize:      cfg.Bus.QueueSize,
		MaxAttempts:    cfg.Bus.MaxAttempts,
		HandlerTimeout: busHandlerTimeout(cfg.Workflow.TaskLease),
		Logger:         log,
	})
	var publishTo ports.EventBus = eventBus
	if opts.WrapBus != nil {
		publishTo = opts.WrapBus(eventBus)
	}

	// The remaining service.Config fields (incoming grace, delivery
	// time-out, feedback and conversation windows, ...) keep the service
	// defaults; none of them is configurable yet.
	orchestrator, err := service.New(service.Config{
		Lease:          cfg.Workflow.TaskLease,
		MaxAttempts:    cfg.Workflow.TaskMaxAttempts,
		ReconcileGrace: cfg.Workflow.ReconcileInterval,
	}, service.Deps{
		Tasks: st.tasks, Employees: st.employees, Inbox: st.inbox, Conversations: st.convos,
		Channels: channels, Bus: publishTo,
		Supervisor: supervisor, Employee: employee, Tools: toolRegistry,
		Clock: clock, Logger: log.With("component", "orchestrator"),
	})
	if err != nil {
		return nil, fmt.Errorf("orchestrator: %w", err)
	}
	if err := orchestrator.Subscribe(eventBus); err != nil {
		return nil, fmt.Errorf("subscribe orchestrator: %w", err)
	}

	routes := map[string]http.Handler{}
	if mockAdapter != nil {
		routes[MockOutboxRoute] = mockAdapter.OutboxHandler()
	}
	handler, err := httpapi.NewHandler(httpapi.Options{
		Channels: channels,
		Sink:     orchestrator,
		Checks:   map[string]ports.Pinger{cfg.Storage.Driver: st.pinger},
		Routes:   routes,
		Logger:   log.With("component", "http"),
	})
	if err != nil {
		return nil, fmt.Errorf("http handler: %w", err)
	}

	var demo *demoRefresher
	if st.reseed != nil {
		demo = newDemoRefresher(clock, cfg.Location, st.reseed, st.seededFor, log.With("component", "demo_data"))
	}

	ok = true
	return &App{
		Handler: handler, Orchestrator: orchestrator, MockChannel: mockAdapter,
		Tasks: st.tasks, Employees: st.employees, CRM: st.crm, Calendar: st.calendar,
		cfg: cfg, log: log, bus: eventBus, pool: st.pool, clock: clock, demo: demo,
	}, nil
}

// postDraftAllowance is how long a bus handler may run past the task lease.
// The orchestrator stops the employee agent a safety margin before the lease
// ends, but what follows a finished draft still has to fit in the handler:
// storing the draft (bounded by the service's 10-second cleanup time-out)
// and delivering the approval card (one LINE API call is bounded by its
// 30-second HTTP client time-out). One minute covers both with room to spare.
const postDraftAllowance = time.Minute

// busHandlerTimeout bounds one bus delivery: a full drafting lease plus
// postDraftAllowance. A handler deadline equal to the lease would cut the
// persistence and card delivery of a draft that used its whole budget, and
// the attempt would be wasted. Running past the lease is safe: the draft is
// stored under its attempt fence, and a card is delivered under an
// idempotency key.
func busHandlerTimeout(lease time.Duration) time.Duration {
	return lease + postDraftAllowance
}

// Start launches the event bus, the reconciler and (when demo data is
// seeded) the demo data refresher, then marks the service ready. ctx only
// bounds startup; background work stops at Shutdown.
func (a *App) Start(ctx context.Context) error {
	bg, cancel := context.WithCancel(context.Background())
	if err := a.bus.Start(bg); err != nil {
		cancel()
		return fmt.Errorf("start event bus: %w", err)
	}
	a.bgCancel = cancel
	a.bgDone.Go(func() { a.Orchestrator.RunReconciler(bg, a.cfg.Workflow.ReconcileInterval) })
	if a.demo != nil {
		a.bgDone.Go(func() { a.demo.run(bg, demoRefreshInterval) })
	}
	a.Handler.SetReady(true)
	return ctx.Err()
}

// RefreshDemoData re-seeds the demo dataset (quotations and seed meetings)
// for the current local date in APP_TIMEZONE when that date differs from the
// day it was last seeded for, and reports whether it did. The background
// refresher started by Start calls it every demoRefreshInterval; it is
// exported so tests (and tools) can drive it with their own clock. It does
// nothing when demo data is not seeded (PostgreSQL with SEED_DEMO_DATA=false).
func (a *App) RefreshDemoData(ctx context.Context) (bool, error) {
	if a.demo == nil {
		return false, nil
	}
	return a.demo.refreshIfDue(ctx)
}

// BeginShutdown makes GET /readyz fail so load balancers stop sending
// traffic. Call it before closing the HTTP listener.
func (a *App) BeginShutdown() { a.Handler.SetReady(false) }

// Shutdown stops background work gracefully: queued and in-flight bus
// messages are given until shutdownCleanupReserve before ctx's deadline to
// finish; then the handlers still running are cancelled and get the reserve
// for their bookkeeping (releasing a lease, storing a finished draft), and
// storage is released. So with a deadline the whole shutdown fits in ctx.
// Unfinished work is not lost — it is state in the database, and the next
// replica's reconciler picks it up.
func (a *App) Shutdown(ctx context.Context) error {
	a.BeginShutdown()
	var errs []error
	drainCtx, cancel := drainContext(ctx)
	defer cancel()
	if err := a.bus.Close(drainCtx); err != nil {
		errs = append(errs, fmt.Errorf("drain event bus: %w", err))
	}
	if a.bgCancel != nil {
		a.bgCancel()
		a.bgDone.Wait()
	}
	if a.pool != nil {
		a.pool.Close()
	}
	return errors.Join(errs...)
}

// shutdownCleanupReserve is the part of the shutdown deadline kept back
// from draining the bus. Once draining stops, the handlers still running are
// cancelled, and the orchestrator gives each of them up to 10 seconds of
// detached bookkeeping (service cleanupTimeout) before it returns; the bus
// waits for that. Reserving it keeps Shutdown inside its deadline, so
// SHUTDOWN_TIMEOUT stays the real upper bound that the container's grace
// period is sized against.
const shutdownCleanupReserve = 10 * time.Second

// drainContext derives the deadline for draining the bus from ctx's:
// shutdownCleanupReserve earlier, or halfway when less than twice the
// reserve is left. Without a deadline it only follows ctx.
func drainContext(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return context.WithCancel(ctx)
	}
	reserve := min(shutdownCleanupReserve, time.Until(deadline)/2)
	return context.WithDeadline(ctx, deadline.Add(-max(reserve, 0)))
}

func openStorage(ctx context.Context, cfg config.Config, clock ports.Clock, log *slog.Logger) (storage, error) {
	today := clock.Now().In(cfg.Location)
	switch cfg.Storage.Driver {
	case config.StorageMemory:
		log.Warn("using in-memory storage: data is lost on restart and not shared between replicas")
		b := memory.NewDemoBackend(today, clock)
		return storage{
			tasks: b.Tasks, employees: b.Employees, inbox: b.Inbox, convos: b.Conversations,
			crm: b.CRM, calendar: b.Calendar, pinger: memory.Pinger{},
			// The memory backend is always the demo dataset.
			reseed:    func(_ context.Context, day time.Time) error { return b.RefreshDemoData(day) },
			seededFor: today,
		}, nil

	case config.StoragePostgres:
		pool, err := postgres.Open(ctx, postgres.Config{
			URL: cfg.Storage.DatabaseURL, MaxConns: cfg.Storage.MaxConns, ConnectTimeout: cfg.Storage.ConnectTimeout,
		})
		if err != nil {
			return storage{}, fmt.Errorf("connect to postgres: %w", err)
		}
		if err := postgres.Migrate(ctx, pool, log.With("component", "migrate")); err != nil {
			pool.Close()
			return storage{}, fmt.Errorf("apply migrations: %w", err)
		}
		st := storage{
			tasks: postgres.NewTaskRepository(pool), employees: postgres.NewEmployeeRepository(pool),
			inbox:  postgres.NewEventInbox(pool),
			convos: postgres.NewConversationRepository(pool, postgres.WithClock(clock)),
			crm:    postgres.NewCRM(pool), calendar: postgres.NewCalendar(pool),
			pinger: postgres.NewPinger(pool), pool: pool,
		}
		if cfg.Seed.DemoData {
			if err := postgres.SeedDemoData(ctx, pool, today); err != nil {
				pool.Close()
				return storage{}, fmt.Errorf("seed demo data: %w", err)
			}
			log.Info("demo data refreshed", "reference_day", today.Format(time.DateOnly))
			// Safe from every replica at once: SeedDemoData runs under the
			// schema lock in one transaction and keeps agent meetings.
			st.reseed = func(ctx context.Context, day time.Time) error { return postgres.SeedDemoData(ctx, pool, day) }
			st.seededFor = today
		}
		return st, nil

	default:
		return storage{}, fmt.Errorf("unsupported storage driver %q", cfg.Storage.Driver)
	}
}

// bindDemoIdentities attaches the configured LINE accounts to the seeded
// boss and subordinate so a demo needs no manual database work.
func bindDemoIdentities(ctx context.Context, seed config.SeedConfig, employees ports.EmployeeRepository, log *slog.Logger) error {
	bindings := []struct {
		externalID, employeeID, env string
	}{
		{seed.BossLINEID, demodata.EmpBoss, "SEED_BOSS_LINE_ID"},
		{seed.StaffLINEID, demodata.EmpXiaoming, "SEED_STAFF_LINE_ID"},
	}
	for _, b := range bindings {
		if b.externalID == "" {
			continue
		}
		err := employees.BindIdentity(ctx, domain.Identity{
			EmployeeID: b.employeeID, Channel: domain.ChannelLINE, ExternalUserID: b.externalID,
		})
		if err != nil {
			return fmt.Errorf("bind %s to %s: %w", b.env, b.employeeID, err)
		}
		log.Info("demo identity bound", "employee_id", b.employeeID, "channel", string(domain.ChannelLINE), "source", b.env)
	}
	return nil
}

func newLLM(cfg config.LLMConfig, log *slog.Logger) (ports.LLMProvider, error) {
	switch cfg.Provider {
	case config.LLMMock:
		log.Warn("using the offline mock LLM: replies are rule-based, not generated by a model")
		return mockllm.NewBrain(mockllm.WithLogger(log.With("component", "mock_llm"))), nil
	case config.LLMOpenAI:
		if cfg.APIKey == "" {
			log.Warn("LLM_API_KEY is empty: requests are sent without an Authorization header")
		}
		client, err := llm.New(llm.Config{
			BaseURL: cfg.BaseURL, APIKey: cfg.APIKey, Model: cfg.Model,
			STTBaseURL: cfg.STTBaseURL, STTAPIKey: cfg.STTAPIKey, STTModel: cfg.STTModel, STTMode: cfg.STTMode,
			DefaultTemperature: cfg.Temperature, Timeout: cfg.Timeout, MaxRetries: cfg.MaxRetries,
			Logger: log,
		})
		if err != nil {
			return nil, fmt.Errorf("llm client: %w", err)
		}
		return client, nil
	default:
		return nil, fmt.Errorf("unsupported LLM provider %q", cfg.Provider)
	}
}

// newChannels registers one adapter per enabled channel, passing each
// through wrap when it is set (tests). Supporting another platform is one
// more block here plus its adapter package.
func newChannels(cfg config.Config, model ports.LLMProvider, employees ports.EmployeeRepository, clock ports.Clock,
	wrap func(ports.ChannelAdapter) ports.ChannelAdapter, log *slog.Logger,
) (ports.ChannelRegistry, *mock.Adapter, error) {
	registry, err := channel.NewRegistry()
	if err != nil {
		return nil, nil, err
	}
	register := func(a ports.ChannelAdapter) error {
		if wrap != nil {
			a = wrap(a)
		}
		return registry.Register(a)
	}

	var enabled []string
	if cfg.LINE.Enabled() {
		adapter, err := line.New(lineConfig(cfg, model, employees, clock, log))
		if err != nil {
			return nil, nil, fmt.Errorf("line adapter: %w", err)
		}
		if err := register(adapter); err != nil {
			return nil, nil, err
		}
		enabled = append(enabled, domain.ChannelLINE.String())
	} else {
		log.Warn("LINE channel is disabled: set LINE_CHANNEL_SECRET and LINE_CHANNEL_ACCESS_TOKEN to enable it")
	}

	var mockAdapter *mock.Adapter
	if cfg.Mock.Enabled {
		mockAdapter = mock.New(mock.Config{
			Token: cfg.Mock.Token, Transcriber: model, Clock: clock, Logger: log.With("component", "mock_channel"),
		})
		if err := register(mockAdapter); err != nil {
			return nil, nil, err
		}
		enabled = append(enabled, domain.ChannelMock.String())
		if cfg.Mock.Token == "" {
			log.Warn("mock channel is enabled without MOCK_CHANNEL_TOKEN: anyone who can reach this server can act as any employee")
		}
	}
	log.Info("channels enabled",
		slog.Any("channels", enabled),
		slog.Bool("line", cfg.LINE.Enabled()),
		slog.Bool("mock_channel", cfg.Mock.Enabled),
		slog.Bool("mock_channel_token_protected", cfg.Mock.Enabled && cfg.Mock.Token != ""))
	return registry, mockAdapter, nil
}

// lineConfig is the LINE adapter's configuration. Its KnownSender keeps
// voice messages of accounts that are not bound to an employee from being
// downloaded and sent to the (paid) speech-to-text service: anyone who adds
// the bot as a friend can send audio.
func lineConfig(cfg config.Config, model ports.LLMProvider, employees ports.EmployeeRepository, clock ports.Clock, log *slog.Logger) line.Config {
	return line.Config{
		ChannelSecret:      cfg.LINE.ChannelSecret,
		ChannelAccessToken: cfg.LINE.ChannelAccessToken,
		Transcriber:        model,
		STTLanguage:        cfg.LLM.STTLanguage,
		STTPrompt:          cfg.LLM.STTPrompt,
		KnownSender:        knownSender(employees, domain.ChannelLINE),
		Clock:              clock,
		Logger:             log.With("component", "line"),
	}
}

// knownSender reports whether an account on channel is bound to an active
// employee. Lookup failures other than "not found" are returned, and the
// LINE adapter then fails open (transcribes anyway).
func knownSender(employees ports.EmployeeRepository, channel domain.ChannelType) func(context.Context, string) (bool, error) {
	return func(ctx context.Context, externalUserID string) (bool, error) {
		_, err := employees.FindByIdentity(ctx, channel, externalUserID)
		switch {
		case err == nil:
			return true, nil
		case errors.Is(err, ports.ErrNotFound):
			return false, nil
		default:
			return false, fmt.Errorf("look up %s account: %w", channel, err)
		}
	}
}
