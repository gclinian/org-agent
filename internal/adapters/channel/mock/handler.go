package mock

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
)

// MaxOutboxWait is the longest long-poll the outbox endpoint accepts.
const MaxOutboxWait = 30 * time.Second

// OutboxResponse is the JSON body served by OutboxHandler.
type OutboxResponse struct {
	Messages []OutboxMessage `json:"messages"`
	// LastSeq is the newest sequence number at the time of the response;
	// pass it as "after" to continue from here.
	LastSeq int64 `json:"last_seq"`
}

// OutboxMessage is one Record as served by OutboxHandler.
type OutboxMessage struct {
	Seq        int64                `json:"seq"`
	Recipient  string               `json:"recipient"`
	Kind       domain.MessageKind   `json:"kind"`
	Text       string               `json:"text"`
	Card       *domain.ApprovalCard `json:"card,omitempty"`
	Report     *domain.TaskReport   `json:"report,omitempty"`
	Actions    []OutboxAction       `json:"actions,omitempty"`
	ReplyToken string               `json:"reply_token,omitempty"`
	// IdempotencyKey is the sender's name for this logical delivery; a
	// retried delivery repeats it.
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	SentAt         string `json:"sent_at"`
}

// OutboxAction is a card button, with Data ready to be posted back to the
// webhook as "action_data".
type OutboxAction struct {
	Type     domain.ActionType `json:"type"`
	Label    string            `json:"label"`
	TaskID   string            `json:"task_id"`
	Revision int               `json:"revision"`
	Data     string            `json:"data"`
}

// OutboxHandler returns a debug endpoint that serves the outbox as JSON so a
// CLI in another process can read what the bot "sent". It accepts GET only,
// with optional query parameters user_id (recipient filter), after (only
// records with a larger sequence number; default 0) and wait (0..30 seconds:
// long-poll until a matching record exists or the time is up; after
// Shutdown it no longer waits). When a token
// is configured the request must carry it in X-Mock-Token.
func (a *Adapter) OutboxHandler() http.Handler {
	return http.HandlerFunc(a.serveOutbox)
}

func (a *Adapter) serveOutbox(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		a.writeError(w, http.StatusMethodNotAllowed, "只支援 GET 方法")
		return
	}
	if !a.authorized(r) {
		a.writeError(w, http.StatusUnauthorized, "X-Mock-Token 驗證失敗")
		return
	}

	q := r.URL.Query()
	recipient := q.Get("user_id")
	var after int64
	if s := q.Get("after"); s != "" {
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil || v < 0 {
			a.writeError(w, http.StatusBadRequest, "after 必須是大於或等於 0 的整數")
			return
		}
		after = v
	}
	var wait time.Duration
	if s := q.Get("wait"); s != "" {
		v, err := strconv.Atoi(s)
		if err != nil || v < 0 || time.Duration(v)*time.Second > MaxOutboxWait {
			a.writeError(w, http.StatusBadRequest, "wait 必須是 0 到 30 之間的整數（秒）")
			return
		}
		wait = time.Duration(v) * time.Second
	}

	if wait > 0 {
		ctx, cancel := context.WithTimeout(r.Context(), wait)
		_, err := a.waitFor(ctx, recipient, after, nil, a.stopping)
		cancel()
		if err != nil && r.Context().Err() != nil {
			// The client went away; nobody is left to answer.
			return
		}
		// Running out of time and a server shutdown (see Shutdown) both
		// end the wait with whatever has arrived so far.
		if err != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, errStopped) {
			a.log.Error("mock outbox wait failed", slog.Any("error", err))
			a.writeError(w, http.StatusInternalServerError, "讀取訊息失敗")
			return
		}
	}

	recs, last := a.snapshot(after, recipient)
	resp := OutboxResponse{Messages: make([]OutboxMessage, 0, len(recs)), LastSeq: last}
	for _, rec := range recs {
		resp.Messages = append(resp.Messages, toOutboxMessage(rec))
	}
	a.writeJSON(w, http.StatusOK, resp)
}

func toOutboxMessage(rec Record) OutboxMessage {
	m := OutboxMessage{
		Seq:            rec.Seq,
		Recipient:      rec.Recipient,
		Kind:           rec.Message.Kind,
		Text:           rec.Text,
		Card:           rec.Message.Card,
		Report:         rec.Message.Report,
		ReplyToken:     rec.Message.ReplyToken,
		IdempotencyKey: rec.IdempotencyKey,
		SentAt:         rec.SentAt.Format(time.RFC3339Nano),
	}
	if rec.Message.Card != nil {
		for _, act := range rec.Message.Card.Actions {
			m.Actions = append(m.Actions, OutboxAction{
				Type:     act.Type,
				Label:    actionLabel(act),
				TaskID:   act.TaskID,
				Revision: act.Revision,
				Data:     act.Encode(),
			})
		}
	}
	return m
}

func actionLabel(a domain.CardAction) string {
	switch {
	case a.Label != "":
		return a.Label
	case a.Type == domain.ActionApprove:
		return domain.LabelApprove
	case a.Type == domain.ActionReject:
		return domain.LabelReject
	default:
		return string(a.Type)
	}
}

func (a *Adapter) writeJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		a.log.Error("mock outbox: encode response", slog.Any("error", err))
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if _, err := w.Write(append(body, '\n')); err != nil {
		a.log.Debug("mock outbox: write response", slog.Any("error", err))
	}
}

func (a *Adapter) writeError(w http.ResponseWriter, status int, msg string) {
	a.writeJSON(w, status, map[string]string{"error": msg})
}
