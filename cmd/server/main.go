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

// offlineKeeps are the .env settings the optional mode tries to keep when it
// drops the rest of the file, in the order tried: mockcli reads the same two
// from the same file, so client and server agree on the address and the
// token for as long as these can be kept.
var offlineKeeps = [][]string{
	{"HTTP_ADDR", "MOCK_CHANNEL_TOKEN"},
	{"HTTP_ADDR"},
	{"MOCK_CHANNEL_TOKEN"},
	nil,
}

// loadConfig applies the .env at path to the process environment (a
// convenience for `go run`: containers get their environment injected) and
// loads the configuration. It reports whether the server may start.
//
// A .env that cannot be read as a whole, or whose settings are not valid, is
// fatal: starting with half of the configuration only hides the cause.
// ORG_AGENT_DOTENV=optional, which only `make run-offline` sets, is the
// exception; see loadOfflineConfig.
func loadConfig(path string, stderr io.Writer) (config.Config, bool) {
	if os.Getenv(dotEnvModeVar) == "optional" {
		return loadOfflineConfig(path, stderr)
	}
	if _, err := config.LoadDotEnv(path); err != nil {
		fmt.Fprintln(stderr, "invalid .env file:", err)
		return config.Config{}, false
	}
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return config.Config{}, false
	}
	return cfg, true
}

// loadOfflineConfig loads the configuration for `make run-offline`, the
// fallback when the real demo breaks. That target takes every setting that
// matters from its command line, so a .env it does not need must not stop
// it:
//
//   - a .env that cannot be read is skipped as a whole with a warning, which
//     is also what mockcli does with such a file;
//   - a .env that reads but makes the configuration invalid is dropped with
//     a warning that says what was kept and where the server listens. The
//     combinations in offlineKeeps are tried in turn and the first that
//     gives a valid configuration wins;
//   - a token the file holds, or may hold, is only given up when the server
//     then listens on loopback, because the mock channel can act as any
//     employee. Dropping the token of the file, and skipping a file that
//     cannot be read, are both refused when that leaves the mock channel
//     without a token on another address (unless MOCK_CHANNEL_TOKEN is set
//     in the environment, even to nothing: the file cannot change it then);
//   - a configuration that is not valid without the file either is fatal:
//     the cause is on the command line or in the environment, and the error
//     is printed without blaming the file;
//   - when nothing sets HTTP_ADDR the server listens on loopback only: the
//     mock channel of the offline mode has no token.
func loadOfflineConfig(path string, stderr io.Writer) (config.Config, bool) {
	preset := environNames()
	_, fileErr := config.LoadDotEnv(path)
	if fileErr != nil {
		fmt.Fprintf(stderr, "warning: the .env file is skipped as a whole (%s=optional): %v\n", dotEnvModeVar, fileErr)
	}
	var added []string // what the file added to the environment: nothing when it was skipped
	for name := range environNames() {
		if !preset[name] {
			added = append(added, name)
		}
	}

	cfg, err := config.LoadFrom(offlineLookup(nil))
	if err == nil {
		// A MOCK_CHANNEL_TOKEN of the environment, also a blank one, wins
		// over the file: skipping the file then loses no token.
		if fileErr != nil && !preset["MOCK_CHANNEL_TOKEN"] && unguardedMock(cfg) {
			fmt.Fprintf(stderr, "the .env file is skipped, so a MOCK_CHANNEL_TOKEN it may hold is not used, and the mock channel does not start on %s without a token: "+
				"correct the .env file, set MOCK_CHANNEL_TOKEN on the command line, or use a loopback HTTP_ADDR\n", cfg.HTTPAddr)
			return config.Config{}, false
		}
		return cfg, true
	}
	refusedAddr := "" // where an attempt would have listened without the token of the file
	if len(added) > 0 {
		for _, keep := range offlineKeeps {
			drop := slices.DeleteFunc(slices.Clone(added), func(name string) bool { return slices.Contains(keep, name) })
			retry, retryErr := config.LoadFrom(offlineLookup(drop))
			if retryErr != nil {
				continue
			}
			if slices.Contains(drop, "MOCK_CHANNEL_TOKEN") && unguardedMock(retry) {
				refusedAddr = retry.HTTPAddr
				continue
			}
			kept := "nothing"
			if names := slices.DeleteFunc(slices.Clone(keep), func(name string) bool { return !slices.Contains(added, name) }); len(names) > 0 {
				kept = strings.Join(names, " and ")
			}
			fmt.Fprintf(stderr, "warning: the settings of the .env file are dropped because they are not valid (%s=optional); kept from the file: %s; listening on %s:\n%v\n",
				dotEnvModeVar, kept, retry.HTTPAddr, err)
			for _, name := range drop {
				os.Unsetenv(name)
			}
			return retry, true
		}
	}
	fmt.Fprintln(stderr, err)
	if refusedAddr != "" {
		fmt.Fprintf(stderr, "the MOCK_CHANNEL_TOKEN of the .env file cannot be used, and the mock channel does not start on %s without a token: "+
			"correct the token in the .env file, set MOCK_CHANNEL_TOKEN on the command line, or use a loopback HTTP_ADDR\n", refusedAddr)
	}
	return config.Config{}, false
}

// unguardedMock reports whether cfg serves the mock channel beyond loopback
// without a token.
func unguardedMock(cfg config.Config) bool {
	return cfg.Mock.Enabled && cfg.Mock.Token == "" && !loopbackAddr(cfg.HTTPAddr)
}

// loopbackAddr reports whether the listen address addr is reachable from
// this machine only.
func loopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

// offlineLookup reads the environment without the variables in hidden, and
// with offlineAddr in place of an HTTP_ADDR that is unset or blank.
func offlineLookup(hidden []string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		value, ok := os.LookupEnv(name)
		if slices.Contains(hidden, name) {
			value, ok = "", false
		}
		if name == "HTTP_ADDR" && strings.TrimSpace(value) == "" {
			return offlineAddr, true
		}
		return value, ok
	}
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
