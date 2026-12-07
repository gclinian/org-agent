// Package httpapi is the inbound HTTP adapter: the generic webhook route,
// the Kubernetes probes and the middleware around them.
//
// It knows nothing about any particular messaging platform. A request to
// POST /webhooks/{channel} is handed to whichever ChannelAdapter the registry
// holds for {channel}, so adding Slack or Teams needs no change here.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"sync/atomic"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// MaxWebhookBytes caps the size of a webhook request body.
const MaxWebhookBytes = 1 << 20

// EventSink receives the unified events parsed from a webhook. Accept must
// return quickly: it only records and queues the event.
type EventSink interface {
	Accept(ctx context.Context, ev domain.IncomingEvent) error
}

// Options configures a Handler.
type Options struct {
	Channels ports.ChannelRegistry
	Sink     EventSink
	// Checks are the dependencies GET /readyz verifies, by name.
	Checks map[string]ports.Pinger
	// CheckTimeout bounds one readiness probe; default 2s.
	CheckTimeout time.Duration
	// Routes are extra handlers keyed by ServeMux pattern, for example
	// "GET /mock/outbox". They sit behind the same middleware.
	Routes map[string]http.Handler
	Logger *slog.Logger
}

// Handler is the service's HTTP surface.
type Handler struct {
	opts  Options
	log   *slog.Logger
	mux   *http.ServeMux
	root  http.Handler
	ready atomic.Bool
}

// NewHandler builds the router. The handler starts "not ready"; call
// SetReady(true) once startup has finished.
func NewHandler(opts Options) (*Handler, error) {
	if opts.Channels == nil {
		return nil, errors.New("httpapi: Channels is required")
	}
	if opts.Sink == nil {
		return nil, errors.New("httpapi: Sink is required")
	}
	if opts.CheckTimeout <= 0 {
		opts.CheckTimeout = 2 * time.Second
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	h := &Handler{opts: opts, log: opts.Logger, mux: http.NewServeMux()}

	h.mux.HandleFunc("POST /webhooks/{channel}", h.handleWebhook)
	h.mux.HandleFunc("GET /healthz", h.handleHealthz)
	h.mux.HandleFunc("GET /readyz", h.handleReadyz)
	for pattern, route := range opts.Routes {
		h.mux.Handle(pattern, route)
	}
	h.root = withRequestID(withRecovery(h.log, withAccessLog(h.log, h.mux)))
	return h, nil
}

// SetReady flips what GET /readyz reports. Setting it to false at the start
// of a graceful shutdown takes the pod out of the load balancer before the
// listener closes.
func (h *Handler) SetReady(ready bool) { h.ready.Store(ready) }

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.root.ServeHTTP(w, r) }

// handleWebhook is the single entry point for every messaging platform.
func (h *Handler) handleWebhook(w http.ResponseWriter, r *http.Request) {
	channel := domain.ChannelType(r.PathValue("channel"))
	log := h.log.With("channel", string(channel), "request_id", RequestID(r.Context()))

	adapter, ok := h.opts.Channels.Get(channel)
	if !ok {
		writeError(w, http.StatusNotFound, "unknown channel")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, MaxWebhookBytes)
	events, err := adapter.ParseWebhook(r)
	if err != nil {
		var tooLarge *http.MaxBytesError
		var reply *ports.WebhookReply
		switch {
		case errors.As(err, &reply):
			// A platform handshake (Slack url_verification, ...): the
			// adapter has authenticated it and says what to answer.
			log.Debug("webhook handshake answered by the adapter", "status", reply.Status)
			writeWebhookReply(w, reply)
		case errors.Is(err, ports.ErrInvalidSignature):
			log.Warn("webhook rejected: invalid signature", "remote", r.RemoteAddr)
			writeError(w, http.StatusUnauthorized, "invalid signature")
		case errors.As(err, &tooLarge):
			writeError(w, http.StatusRequestEntityTooLarge, "payload too large")
		case errors.Is(err, ports.ErrBadWebhook):
			log.Warn("webhook rejected: malformed payload", "error", err)
			writeError(w, http.StatusBadRequest, err.Error())
		default:
			log.Error("webhook parsing failed", "error", err)
			writeError(w, http.StatusInternalServerError, "internal error")
		}
		return
	}

	// The platform has given us these events; they must be accepted even if
	// the client goes away, so detach from the request's cancellation.
	ctx := context.WithoutCancel(r.Context())
	for _, ev := range events {
		if err := h.opts.Sink.Accept(ctx, ev); err != nil {
			// Failing the request makes the platform redeliver the batch;
			// events accepted before this one are de-duplicated on retry.
			if errors.Is(err, ports.ErrBusFull) || errors.Is(err, ports.ErrBusClosed) {
				log.Warn("webhook deferred: cannot queue event", "event_id", ev.ID, "error", err)
				w.Header().Set("Retry-After", "5")
				writeError(w, http.StatusServiceUnavailable, "busy, retry later")
				return
			}
			log.Error("webhook failed: cannot accept event", "event_id", ev.ID, "error", err)
			writeError(w, http.StatusInternalServerError, "internal error")
			return
		}
	}
	log.Info("webhook accepted", "events", len(events))
	writeJSON(w, http.StatusOK, map[string]any{"accepted": len(events)})
}

// handleHealthz is the liveness probe: the process is up and serving.
func (h *Handler) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleReadyz is the readiness probe: startup is complete, shutdown has not
// begun, and every dependency answers.
func (h *Handler) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if !h.ready.Load() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "not_ready", "reason": "starting up or shutting down"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.opts.CheckTimeout)
	defer cancel()

	names := make([]string, 0, len(h.opts.Checks))
	for name := range h.opts.Checks {
		names = append(names, name)
	}
	sort.Strings(names)

	checks := make(map[string]string, len(names))
	healthy := true
	for _, name := range names {
		if err := h.opts.Checks[name].Ping(ctx); err != nil {
			healthy = false
			checks[name] = "unavailable"
			h.log.Warn("readiness check failed", "check", name, "error", err)
			continue
		}
		checks[name] = "ok"
	}
	if !healthy {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "not_ready", "checks": checks})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ready", "checks": checks, "channels": h.opts.Channels.Types()})
}

// writeWebhookReply writes an adapter's handshake response as it is: status
// 0 means 200 and an empty content type means plain text.
func writeWebhookReply(w http.ResponseWriter, reply *ports.WebhookReply) {
	status := reply.Status
	if status == 0 {
		status = http.StatusOK
	}
	contentType := reply.ContentType
	if contentType == "" {
		contentType = "text/plain; charset=utf-8"
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	_, _ = w.Write(reply.Body)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
