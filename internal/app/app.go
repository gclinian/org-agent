// Package app is the composition root: it turns a Config into a fully wired
// service. It is the only package (besides cmd/) that knows which concrete
// adapter implements which port.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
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

	// WrapBus, WrapChannel and WrapInbox let tests interpose on the event
	// bus the orchestrator publishes to, on every channel adapter and on the
	// event inbox (to lose a message or fail a delivery on purpose, or to
	// observe the inbox bookkeeping). The orchestrator still subscribes to
	// the real bus. Production leaves them nil.
	WrapBus     func(ports.EventBus) ports.EventBus
	WrapChannel func(ports.ChannelAdapter) ports.ChannelAdapter
	WrapInbox   func(ports.EventInbox) ports.EventInbox
	// ConfigureLINE adjusts the LINE adapter's configuration before it is
	// built (tests point it at a fake Messaging API). Production leaves it
	// nil.
	ConfigureLINE func(*line.Config)
}

// App is the wired service. Create it with New, then Start it, serve
// Handler, and finally call Stop (or Shutdown when it serves no HTTP).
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

	logModelSetup(log, cfg.LLM)
	logVoiceSetup(log, cfg.LLM, model)

	channels, mockAdapter, err := newChannels(cfg, model, st.employees, clock, opts.WrapChannel, opts.ConfigureLINE, log)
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

	grace := incomingGrace(cfg.LLM)
	eventBus := bus.NewInProcess(bus.Config{
		Workers:        cfg.Bus.Workers,
		QueueSize:      cfg.Bus.QueueSize,
		MaxAttempts:    cfg.Bus.MaxAttempts,
		HandlerTimeout: busHandlerTimeout(cfg.Workflow.TaskLease, grace),
		Logger:         log,
	})
	var publishTo ports.EventBus = eventBus
	if opts.WrapBus != nil {
		publishTo = opts.WrapBus(eventBus)
	}

	// IncomingGrace follows the LLM settings (see incomingGrace). The other
	// service.Config fields (delivery time-out and minimum attempts,
	// feedback and conversation windows, conversation retention, ...) keep
	// the service defaults; none of them is configurable.
	log.Info("workflow timing",
		slog.Duration("task_lease", cfg.Workflow.TaskLease),
		slog.Duration("incoming_grace", grace),
		slog.Duration("bus_handler_timeout", busHandlerTimeout(cfg.Workflow.TaskLease, grace)),
		slog.Duration("reconcile_interval", cfg.Workflow.ReconcileInterval),
		slog.Duration("shutdown_timeout", cfg.ShutdownTimeout))
	inbox := st.inbox
	if opts.WrapInbox != nil {
		inbox = opts.WrapInbox(inbox)
	}
	orchestrator, err := service.New(service.Config{
		Lease:          cfg.Workflow.TaskLease,
		MaxAttempts:    cfg.Workflow.TaskMaxAttempts,
		ReconcileGrace: cfg.Workflow.ReconcileInterval,
		IncomingGrace:  grace,
	}, service.Deps{
		Tasks: st.tasks, Employees: st.employees, Inbox: inbox, Conversations: st.convos,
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

// busHandlerTimeout bounds one bus delivery: the longer of a full drafting
// lease plus postDraftAllowance and the incoming grace. A handler deadline
// equal to the lease would cut the persistence and card delivery of a draft
// that used its whole budget, and the attempt would be wasted. Running past
// the lease is safe: the draft is stored under its attempt fence, and a card
// is delivered under an idempotency key. The handling of an inbound event is
// cut off by the orchestrator itself, safely inside the incoming grace; the
// bus deadline only has to leave it that time.
func busHandlerTimeout(lease, incomingGrace time.Duration) time.Duration {
	return max(lease+postDraftAllowance, incomingGrace)
}

// Inputs of incomingGrace. One supervisor turn is one chat call, which the
// LLM client tries up to LLM_MAX_RETRIES+1 times, each attempt bounded by
// LLM_TIMEOUT, with a back-off of at most llmRetryWait in between (the
// client caps its exponential back-off at 8s; a longer Retry-After from the
// provider can exceed it, and the turn is then cut off and handled again).
// incomingTurnOverhead covers the rest of the turn: loading the roster and
// the conversation, creating tasks and sending the reply.
// incomingSafetyMargin mirrors the part of the grace the orchestrator keeps
// back from the handling (at most 30s).
const (
	llmRetryWait         = 10 * time.Second
	incomingTurnOverhead = time.Minute
	incomingSafetyMargin = 30 * time.Second
)

// incomingGrace is service.Config.IncomingGrace: how long an inbound event
// may stay unprocessed after a worker started on it before the reconciler
// hands it out again. It is the service default (5m) unless the configured
// LLM timeouts need more: the orchestrator cuts the handling off a little
// before the grace ends, and a cut-off turn answers nothing and is retried,
// so the grace must outlast one complete supervisor turn.
func incomingGrace(cfg config.LLMConfig) time.Duration {
	if cfg.Provider != config.LLMOpenAI {
		return service.DefaultIncomingGrace
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = llm.DefaultTimeout
	}
	retries := max(cfg.MaxRetries, 0)
	turn := time.Duration(retries+1)*timeout + time.Duration(retries)*llmRetryWait + incomingTurnOverhead
	return max(service.DefaultIncomingGrace, turn+incomingSafetyMargin)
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
// traffic, and ends the mock channel's pending outbox long-polls (and makes
// later ones answer at once), so an idle GET /mock/outbox?wait=30 does not
// hold the HTTP drain. Call it before closing the HTTP listener. It is
// idempotent.
func (a *App) BeginShutdown() {
	a.Handler.SetReady(false)
	if a.MockChannel != nil {
		a.MockChannel.Shutdown()
	}
}

// HTTPServer is the part of *http.Server that Stop drives.
type HTTPServer interface {
	// Shutdown stops accepting connections and waits for active requests
	// until ctx ends.
	Shutdown(ctx context.Context) error
	// Close closes every connection at once.
	Close() error
}

// Stop shuts the whole service down gracefully inside ctx's deadline
// (SHUTDOWN_TIMEOUT): it fails readiness, drains the HTTP server, drains
// the event bus, and releases storage. The deadline is split up front by
// planShutdown, so a slow HTTP request cannot take the bus's drain time or
// the cleanup reserve. HTTP requests still running when the HTTP drain ends
// are cut off. server may be nil (no HTTP server to drain). Unfinished work
// is not lost: it is state in the database, and the next replica's
// reconciler picks it up.
func (a *App) Stop(ctx context.Context, server HTTPServer) error {
	plan := planShutdown(ctx, time.Now())
	a.BeginShutdown()
	var errs []error
	if server != nil {
		httpCtx, cancel := plan.httpContext(ctx)
		err := server.Shutdown(httpCtx)
		cancel()
		if err != nil {
			errs = append(errs, fmt.Errorf("drain http server: %w", err))
			a.log.Warn("http requests still running at the end of the http drain are cut off", "error", err)
			if cerr := server.Close(); cerr != nil {
				errs = append(errs, fmt.Errorf("close http server: %w", cerr))
			}
		}
	}
	if err := a.stopBackground(ctx, plan); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Shutdown is Stop without an HTTP server: the bus gets the time the HTTP
// drain would have had.
func (a *App) Shutdown(ctx context.Context) error {
	a.BeginShutdown()
	return a.stopBackground(ctx, planShutdown(ctx, time.Now()))
}

// stopBackground drains the bus until plan.drainUntil (then the handlers
// still running are cancelled and the bus waits for their bookkeeping),
// stops the reconciler and the demo refresher, and releases storage.
func (a *App) stopBackground(ctx context.Context, plan shutdownPlan) error {
	var errs []error
	drainCtx, cancel := plan.drainContext(ctx)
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

// The shutdown budget. Stop splits the time T left until its deadline
// (SHUTDOWN_TIMEOUT, 25s by default) into three consecutive phases:
//
//	HTTP drain   T - R - B   in-flight requests finish (10s by default)
//	bus drain    >= B        queued and running handlers finish; it also
//	                         gets whatever the HTTP drain left unused
//	cleanup      R           the handlers still running are cancelled and
//	                         get up to the service's 10s cleanup time-out
//	                         to release their leases and store finished
//	                         drafts; then storage is released
//
// with R = min(shutdownCleanupReserve, 2T/5) and B = min(minBusDrain, T/5),
// so a short test deadline is split in the same proportions. Every phase
// ends at a fixed point measured from the start, never from what an earlier
// phase left over, so the process exits within T. The container's grace
// period must cover the preStop hook plus SHUTDOWN_TIMEOUT plus slack:
// docker-compose.yml (no preStop) waits 40s, deploy/k8s (5s preStop) 45s.
const (
	// shutdownCleanupReserve is the part of the budget kept back for the
	// detached bookkeeping of cancelled handlers (service cleanupTimeout).
	shutdownCleanupReserve = 10 * time.Second
	// minBusDrain is the drain time the bus gets however long the HTTP
	// drain takes.
	minBusDrain = 5 * time.Second
)

// shutdownPlan holds the absolute end of each phase; zero times mean the
// caller set no deadline and the phases only follow ctx.
type shutdownPlan struct {
	httpUntil  time.Time
	drainUntil time.Time
}

// planShutdown splits the time from now until ctx's deadline as described
// above.
func planShutdown(ctx context.Context, now time.Time) shutdownPlan {
	deadline, ok := ctx.Deadline()
	if !ok {
		return shutdownPlan{}
	}
	total := max(deadline.Sub(now), 0)
	reserve := min(shutdownCleanupReserve, total*2/5)
	bus := min(minBusDrain, total/5)
	return shutdownPlan{
		httpUntil:  deadline.Add(-reserve - bus),
		drainUntil: deadline.Add(-reserve),
	}
}

// httpContext bounds the HTTP drain.
func (p shutdownPlan) httpContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if p.httpUntil.IsZero() {
		return context.WithCancel(ctx)
	}
	return context.WithDeadline(ctx, p.httpUntil)
}

// drainContext bounds the bus drain.
func (p shutdownPlan) drainContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if p.drainUntil.IsZero() {
		return context.WithCancel(ctx)
	}
	return context.WithDeadline(ctx, p.drainUntil)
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
		client, err := llm.New(LLMClientConfig(cfg, log))
		if err != nil {
			return nil, fmt.Errorf("llm client: %w", err)
		}
		return client, nil
	default:
		return nil, fmt.Errorf("unsupported LLM provider %q", cfg.Provider)
	}
}

// LLMClientConfig maps the LLM configuration onto the client's. It is
// exported so the preflight check builds exactly the client the server
// uses.
func LLMClientConfig(cfg config.LLMConfig, log *slog.Logger) llm.Config {
	// LLM_MAX_RETRIES=0 means no retries; the client reads 0 as "default".
	retries := cfg.MaxRetries
	if retries == 0 {
		retries = -1
	}
	return llm.Config{
		BaseURL: cfg.BaseURL, APIKey: cfg.APIKey, Model: cfg.Model,
		ReasoningEffort:    cfg.ReasoningEffort,
		DefaultTemperature: cfg.Temperature, Timeout: cfg.Timeout, MaxRetries: retries,
		STTBaseURL: cfg.STTBaseURL, STTAPIKey: cfg.STTAPIKey, STTModel: cfg.STTModel, STTMode: cfg.STTMode,
		Logger: log,
	}
}

// newChannels registers one adapter per enabled channel, passing each
// through wrap when it is set (tests). Supporting another platform is one
// more block here plus its adapter package.
func newChannels(cfg config.Config, model ports.LLMProvider, employees ports.EmployeeRepository, clock ports.Clock,
	wrap func(ports.ChannelAdapter) ports.ChannelAdapter, configureLINE func(*line.Config), log *slog.Logger,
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
		lineCfg := lineConfig(cfg, model, employees, clock, log)
		if configureLINE != nil {
			configureLINE(&lineCfg)
		}
		adapter, err := line.New(lineCfg)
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
			switch {
			case loopbackAddr(cfg.HTTPAddr):
				log.Info("mock channel is enabled without MOCK_CHANNEL_TOKEN; the server listens on loopback only, so only this machine can use it",
					slog.String("http_addr", cfg.HTTPAddr))
			case loopbackHost(cfg.PublishedBind):
				log.Info("mock channel is enabled without MOCK_CHANNEL_TOKEN; docker compose publishes the port on loopback only (APP_BIND), so only this machine can use it",
					slog.String("http_addr", cfg.HTTPAddr), slog.String("published_bind", cfg.PublishedBind))
			default:
				log.Warn("mock channel is enabled without MOCK_CHANNEL_TOKEN and HTTP_ADDR is not a loopback address: anyone who can reach the port can act as any employee; listen on loopback (HTTP_ADDR=127.0.0.1:8080), publish the port on loopback only (docker compose does unless APP_BIND says otherwise), or set MOCK_CHANNEL_TOKEN",
					slog.String("http_addr", cfg.HTTPAddr), slog.String("published_bind", cfg.PublishedBind))
			}
		}
	}
	log.Info("channels enabled",
		slog.Any("channels", enabled),
		slog.Bool("line", cfg.LINE.Enabled()),
		slog.Bool("mock_channel", cfg.Mock.Enabled),
		slog.Bool("mock_channel_token_protected", cfg.Mock.Enabled && cfg.Mock.Token != ""))
	return registry, mockAdapter, nil
}

// loopbackAddr reports whether the listen address addr (HTTP_ADDR) accepts
// connections from this machine only: its host is "localhost" or a loopback
// IP. An empty host (":8080") listens on every interface; a host name other
// than localhost is not resolved and counts as reachable from outside.
func loopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	return loopbackHost(host)
}

// loopbackHost reports whether host is "localhost" or a loopback IP. It is
// also how config.Config.PublishedBind (the interface docker compose
// publishes the port on) is judged; an empty host is not loopback.
func loopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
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
