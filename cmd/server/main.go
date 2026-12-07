// Command server runs the org-agent service.
//
//	org-agent              start the HTTP server
//	org-agent healthcheck  probe the local server's /readyz (container HEALTHCHECK)
//	org-agent version      print the build version
package main

import (
	"context"
	"errors"
	"fmt"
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
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "healthcheck":
			os.Exit(healthcheck())
		case "version", "-version", "--version":
			fmt.Println(version)
			return
		default:
			fmt.Fprintf(os.Stderr, "unknown command %q (commands: healthcheck, version)\n", os.Args[1])
			os.Exit(2)
		}
	}
	os.Exit(run())
}

func run() int {
	// Convenience for `go run`: containers get their environment injected.
	if _, err := config.LoadDotEnv(".env"); err != nil {
		fmt.Fprintln(os.Stderr, "warning:", err)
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

	// SHUTDOWN_TIMEOUT bounds everything below: the HTTP drain and the bus
	// drain share it, and App.Shutdown stops draining 10s before it so the
	// handlers it then cancels can still release their leases inside it.
	// Size the container's grace period as preStop sleep + SHUTDOWN_TIMEOUT
	// plus a little slack (5s + 25s < 40s in deploy/k8s).
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()

	// 1. Fail readiness so no new traffic is routed here.
	application.BeginShutdown()
	// 2. Stop accepting connections and let in-flight requests finish.
	if err := server.Shutdown(shutdownCtx); err != nil {
		logger.Warn("http server did not shut down cleanly", "error", err)
		exit = 1
	}
	// 3. Drain queued and in-flight work (keeping the cleanup reserve), then
	//    release the database.
	if err := application.Shutdown(shutdownCtx); err != nil {
		logger.Warn("background work did not drain before the timeout; it will resume on the next start", "error", err)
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
