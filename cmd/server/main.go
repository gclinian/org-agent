// Command server runs the org-agent service.
//
//	org-agent              start the HTTP server
//	org-agent preflight    check .env against the real database, LLM, speech-to-text
//	                       and LINE without starting the service (see -h)
//	org-agent healthcheck  probe the local server's /readyz (container HEALTHCHECK)
//	org-agent version      print the build version
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	// Embed the IANA time zone database so Asia/Taipei resolves in minimal
	// container images that ship without /usr/share/zoneinfo.
	_ "time/tzdata"

	"github.com/gclinian/org-agent/internal/adapters/httpapi"
	"github.com/gclinian/org-agent/internal/app"
	"github.com/gclinian/org-agent/internal/config"
	"github.com/gclinian/org-agent/internal/preflight"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "healthcheck":
			os.Exit(healthcheck())
		case "preflight":
			os.Exit(preflight.Main(os.Args[2:], os.Stdout, os.Stderr))
		case "version", "-version", "--version":
			fmt.Println(version)
			return
		default:
			fmt.Fprintf(os.Stderr, "unknown command %q (commands: preflight, healthcheck, version; no command starts the server)\n", os.Args[1])
			os.Exit(2)
		}
	}
	os.Exit(run())
}

// dotEnvModeVar selects what a .env that cannot be used does to the server:
// nothing set stops it, "optional" goes on without the file.
const dotEnvModeVar = "ORG_AGENT_DOTENV"

// offlineAddr is where the server listens in the optional mode when nothing
// sets HTTP_ADDR.
const offlineAddr = "127.0.0.1:8080"

// offlineKept are the .env settings the optional mode keeps when it drops
// the rest of the file: mockcli reads the same two from the same file, so
// client and server still agree on the address and the token.
var offlineKept = []string{"HTTP_ADDR", "MOCK_CHANNEL_TOKEN"}

// loadConfig applies the .env at path to the process environment (a
// convenience for `go run`: containers get their environment injected) and
// loads the configuration. It reports whether the server may start.
//
// A .env that cannot be read as a whole, or whose settings are not valid, is
// fatal: starting with half of the configuration only hides the cause.
//
// The exception is ORG_AGENT_DOTENV=optional, which `make run-offline` sets.
// That target is the fallback when the real demo breaks. It takes every
// setting that matters from its command line, so it must not be stopped by a
// file it does not need:
//
//   - a .env that cannot be read is skipped as a whole with a warning, which
//     is also what mockcli does with such a file;
//   - a .env that reads but makes the configuration invalid is dropped with
//     a warning, except for offlineKept, and the configuration is loaded
//     again; an error that remains is fatal;
//   - when nothing sets HTTP_ADDR the server listens on loopback only: the
//     mock channel of the offline mode has no token.
func loadConfig(path string, stderr io.Writer) (config.Config, bool) {
	optional := os.Getenv(dotEnvModeVar) == "optional"
	preset := environNames()
	if _, err := config.LoadDotEnv(path); err != nil {
		if !optional {
			fmt.Fprintln(stderr, "invalid .env file:", err)
			return config.Config{}, false
		}
		fmt.Fprintf(stderr, "warning: the .env file is skipped as a whole (%s=optional): %v\n", dotEnvModeVar, err)
	}
	if optional && os.Getenv("HTTP_ADDR") == "" {
		os.Setenv("HTTP_ADDR", offlineAddr)
	}
	cfg, err := config.Load()
	if err != nil && optional && dropEnvFile(preset) {
		fmt.Fprintf(stderr, "warning: the settings of the .env file are dropped, except %s (%s=optional), because they are not valid:\n%v\n",
			strings.Join(offlineKept, " and "), dotEnvModeVar, err)
		if os.Getenv("HTTP_ADDR") == "" {
			os.Setenv("HTTP_ADDR", offlineAddr)
		}
		cfg, err = config.Load()
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return config.Config{}, false
	}
	return cfg, true
}

// environNames returns the names of the variables set in the environment.
func environNames() map[string]bool {
	names := map[string]bool{}
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		names[name] = true
	}
	return names
}

// dropEnvFile unsets what the .env added to the environment: every variable
// that is not in preset, the names set before the file was applied, except
// offlineKept. It reports whether it unset anything.
func dropEnvFile(preset map[string]bool) bool {
	dropped := false
	for name := range environNames() {
		if preset[name] || slices.Contains(offlineKept, name) {
			continue
		}
		os.Unsetenv(name)
		dropped = true
	}
	return dropped
}

func run() int {
	cfg, ok := loadConfig(".env", os.Stderr)
	if !ok {
		return 2
	}

	logger := newLogger(cfg)
	slog.SetDefault(logger)
	logger.Info("starting org-agent", "version", version, "config", cfg)

	// The first SIGINT/SIGTERM starts a graceful shutdown.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	application, err := app.New(ctx, app.Options{Config: cfg, Logger: logger})
	if err != nil {
		logger.Error("startup failed", "error", err)
		return 1
	}
	if err := application.Start(ctx); err != nil {
		logger.Error("startup failed", "error", err)
		_ = application.Shutdown(context.Background())
		return 1
	}

	server := httpapi.NewServer(cfg.HTTPAddr, application.Handler)
	serveErr := make(chan error, 1)
	go func() {
		logger.Info("http server listening", "addr", cfg.HTTPAddr)
		serveErr <- server.ListenAndServe()
	}()

	exit := 0
	select {
	case <-ctx.Done():
		logger.Info("shutdown signal received", "timeout", cfg.ShutdownTimeout.String())
	case err := <-serveErr:
		if !errors.Is(err, http.ErrServerClosed) {
			logger.Error("http server failed", "error", err)
			exit = 1
		}
	}
	// From now on a second signal terminates the process immediately.
	stop()

	// SHUTDOWN_TIMEOUT bounds everything below. App.Stop splits it into the
	// HTTP drain, the bus drain and the cleanup reserve; the arithmetic and
	// the container grace periods it implies are documented in one place,
	// next to planShutdown in internal/app.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	if err := application.Stop(shutdownCtx, server); err != nil {
		logger.Warn("shutdown was not clean; unfinished work resumes on the next start", "error", err)
		exit = 1
	}
	logger.Info("org-agent stopped")
	return exit
}

func newLogger(cfg config.Config) *slog.Logger {
	opts := &slog.HandlerOptions{Level: cfg.LogLevel}
	var handler slog.Handler
	if cfg.LogFormat == "text" {
		handler = slog.NewTextHandler(os.Stdout, opts)
	} else {
		handler = slog.NewJSONHandler(os.Stdout, opts)
	}
	return slog.New(handler).With("service", "org-agent")
}

// healthcheck performs GET /readyz against the local listener and returns a
// process exit code. It exists because the runtime image has no shell or curl.
func healthcheck() int {
	addr := os.Getenv("HTTP_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "healthcheck: invalid HTTP_ADDR:", err)
		return 1
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://" + net.JoinHostPort("127.0.0.1", port) + "/readyz")
	if err != nil {
		fmt.Fprintln(os.Stderr, "healthcheck:", err)
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, "healthcheck: status", resp.StatusCode)
		return 1
	}
	return 0
}
