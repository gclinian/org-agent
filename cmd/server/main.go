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

// dotEnvModeVar selects what a .env that cannot be read does to the server:
// nothing set stops it, "optional" goes on without the file.
const dotEnvModeVar = "ORG_AGENT_DOTENV"

// offlineAddr is where the server listens when a skipped .env leaves
// HTTP_ADDR unset.
const offlineAddr = "127.0.0.1:8080"

// loadEnvFile applies the .env at path to the process environment, a
// convenience for `go run`: containers get their environment injected. It
// reports whether the server may go on.
//
// A .env that cannot be read as a whole is fatal: starting with half of the
// configuration only hides the cause. The exception is ORG_AGENT_DOTENV=
// optional, which `make run-offline` sets. That target is the fallback when
// the real demo breaks, it takes every setting that matters from its command
// line, and it must not be stopped by a line it would ignore anyway. The file
// is then skipped as a whole with a warning, which is also what mockcli does
// with such a file, so the two still agree on the address and the token. The
// skipped file may have held HTTP_ADDR, and the mock channel has no token
// without the file, so the server then listens on loopback only.
func loadEnvFile(path string, stderr io.Writer) bool {
	_, err := config.LoadDotEnv(path)
	if err == nil {
		return true
	}
	if os.Getenv(dotEnvModeVar) != "optional" {
		fmt.Fprintln(stderr, "invalid .env file:", err)
		return false
	}
	fmt.Fprintf(stderr, "warning: the .env file is skipped as a whole (%s=optional): %v\n", dotEnvModeVar, err)
	if os.Getenv("HTTP_ADDR") == "" {
		os.Setenv("HTTP_ADDR", offlineAddr)
	}
	return true
}

func run() int {
	if !loadEnvFile(".env", os.Stderr) {
		return 2
	}
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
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
