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
	// Tasks and Calendar give tests read access to persisted state.
	Tasks    ports.TaskRepository
	Calendar ports.CalendarGateway

	cfg   config.Config
	log   *slog.Logger
	bus   *bus.InProcess
	pool  *pgxpool.Pool // nil with the memory driver
	clock ports.Clock

	bgCancel context.CancelFunc
	bgDone   sync.WaitGroup
}

// storage is the set of persistence ports plus how to release them.
type storage struct {
	tasks     ports.TaskRepository
	employees ports.EmployeeRepository
	inbox     ports.EventInbox
	crm       ports.CRMGateway
	calendar  ports.CalendarGateway
	pinger    ports.Pinger
	pool      *pgxpool.Pool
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

	channels, mockAdapter, err := newChannels(cfg, model, clock, log)
	if err != nil {
		return nil, err
	}

	toolRegistry, err := tools.NewRegistry(tools.Builtin(st.crm, st.calendar, clock, cfg.Location)...)
	if err != nil {
		return nil, fmt.Errorf("register tools: %w", err)
	}

	supervisor, err := agent.NewSupervisor(agent.SupervisorConfig{
		LLM: model, Location: cfg.Location, Logger: log.With("component", "supervisor_agent"),
	})
	if err != nil {
		return nil, fmt.Errorf("supervisor agent: %w", err)
	}
	employee, err := agent.NewEmployee(agent.EmployeeConfig{
		LLM: model, Tools: toolRegistry, Location: cfg.Location,
		Logger: log.With("component", "employee_agent"), MaxSteps: cfg.Workflow.AgentMaxSteps,
	})
	if err != nil {
		return nil, fmt.Errorf("employee agent: %w", err)
	}

	eventBus := bus.NewInProcess(bus.Config{
		Workers:     cfg.Bus.Workers,
		QueueSize:   cfg.Bus.QueueSize,
		MaxAttempts: cfg.Bus.MaxAttempts,
		// A delivery must not outlive the lease it works under; past that
		// point another replica may legitimately take the task over.
		HandlerTimeout: cfg.Workflow.TaskLease,
		Logger:         log.With("component", "bus"),
	})

	orchestrator, err := service.New(service.Config{
		Lease:          cfg.Workflow.TaskLease,
		MaxAttempts:    cfg.Workflow.TaskMaxAttempts,
		ReconcileGrace: cfg.Workflow.ReconcileInterval,
	}, service.Deps{
		Tasks: st.tasks, Employees: st.employees, Inbox: st.inbox,
		Channels: channels, Bus: eventBus,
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

	ok = true
	return &App{
		Handler: handler, Orchestrator: orchestrator, MockChannel: mockAdapter,
		Tasks: st.tasks, Calendar: st.calendar,
		cfg: cfg, log: log, bus: eventBus, pool: st.pool, clock: clock,
	}, nil
}

// Start launches the event bus and the reconciler, then marks the service
// ready. ctx only bounds startup; background work stops at Shutdown.
func (a *App) Start(ctx context.Context) error {
	bg, cancel := context.WithCancel(context.Background())
	if err := a.bus.Start(bg); err != nil {
		cancel()
		return fmt.Errorf("start event bus: %w", err)
	}
	a.bgCancel = cancel
	a.bgDone.Add(1)
	go func() {
		defer a.bgDone.Done()
		a.Orchestrator.RunReconciler(bg, a.cfg.Workflow.ReconcileInterval)
	}()
	a.Handler.SetReady(true)
	return ctx.Err()
}

// BeginShutdown makes GET /readyz fail so load balancers stop sending
// traffic. Call it before closing the HTTP listener.
func (a *App) BeginShutdown() { a.Handler.SetReady(false) }

// Shutdown stops background work gracefully: queued and in-flight bus
// messages are given until ctx is done to finish, then storage is released.
// Unfinished work is not lost — it is state in the database, and the next
// replica's reconciler picks it up.
func (a *App) Shutdown(ctx context.Context) error {
	a.BeginShutdown()
	var errs []error
	if err := a.bus.Close(ctx); err != nil {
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

func openStorage(ctx context.Context, cfg config.Config, clock ports.Clock, log *slog.Logger) (storage, error) {
	switch cfg.Storage.Driver {
	case config.StorageMemory:
		log.Warn("using in-memory storage: data is lost on restart and not shared between replicas")
		b := memory.NewDemoBackend(clock.Now(), clock)
		return storage{tasks: b.Tasks, employees: b.Employees, inbox: b.Inbox, crm: b.CRM, calendar: b.Calendar, pinger: memory.Pinger{}}, nil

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
		if cfg.Seed.DemoData {
			if err := postgres.SeedDemoData(ctx, pool, clock.Now()); err != nil {
				pool.Close()
				return storage{}, fmt.Errorf("seed demo data: %w", err)
			}
			log.Info("demo data refreshed", "reference_day", clock.Now().Format("2006-01-02"))
		}
		return storage{
			tasks: postgres.NewTaskRepository(pool), employees: postgres.NewEmployeeRepository(pool),
			inbox: postgres.NewEventInbox(pool), crm: postgres.NewCRM(pool), calendar: postgres.NewCalendar(pool),
			pinger: postgres.NewPinger(pool), pool: pool,
		}, nil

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
			STTBaseURL: cfg.STTBaseURL, STTAPIKey: cfg.STTAPIKey, STTModel: cfg.STTModel,
			DefaultTemperature: cfg.Temperature, Timeout: cfg.Timeout, MaxRetries: cfg.MaxRetries,
			Logger: log.With("component", "llm"),
		})
		if err != nil {
			return nil, fmt.Errorf("llm client: %w", err)
		}
		return client, nil
	default:
		return nil, fmt.Errorf("unsupported LLM provider %q", cfg.Provider)
	}
}

// newChannels registers one adapter per enabled channel. Supporting another
// platform is one more block here plus its adapter package.
func newChannels(cfg config.Config, model ports.LLMProvider, clock ports.Clock, log *slog.Logger) (ports.ChannelRegistry, *mock.Adapter, error) {
	registry, err := channel.NewRegistry()
	if err != nil {
		return nil, nil, err
	}

	if cfg.LINE.Enabled() {
		adapter, err := line.New(line.Config{
			ChannelSecret:      cfg.LINE.ChannelSecret,
			ChannelAccessToken: cfg.LINE.ChannelAccessToken,
			Transcriber:        model,
			STTLanguage:        cfg.LLM.STTLanguage,
			STTPrompt:          cfg.LLM.STTPrompt,
			Clock:              clock,
			Logger:             log.With("component", "line"),
		})
		if err != nil {
			return nil, nil, fmt.Errorf("line adapter: %w", err)
		}
		if err := registry.Register(adapter); err != nil {
			return nil, nil, err
		}
	} else {
		log.Warn("LINE channel is disabled: set LINE_CHANNEL_SECRET and LINE_CHANNEL_ACCESS_TOKEN to enable it")
	}

	var mockAdapter *mock.Adapter
	if cfg.Mock.Enabled {
		mockAdapter = mock.New(mock.Config{
			Token: cfg.Mock.Token, Transcriber: model, Clock: clock, Logger: log.With("component", "mock_channel"),
		})
		if err := registry.Register(mockAdapter); err != nil {
			return nil, nil, err
		}
		if cfg.Mock.Token == "" {
			log.Warn("mock channel is enabled without MOCK_CHANNEL_TOKEN: anyone who can reach this server can act as any employee")
		}
	}
	return registry, mockAdapter, nil
}
