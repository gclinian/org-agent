package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	kindText         = "text"
	kindApprovalCard = "approval_card"
	kindTaskReport   = "task_report"

	tokenHeader = "X-Mock-Token"
)

// outboxAction is a button on an approval card as the outbox reports it.
type outboxAction struct {
	Type     string `json:"type"`
	Label    string `json:"label"`
	TaskID   string `json:"task_id"`
	Revision int    `json:"revision"`
	Data     string `json:"data"`
}

// outboxMessage is one message the bot sent through the mock channel.
type outboxMessage struct {
	Seq       int64          `json:"seq"`
	Recipient string         `json:"recipient"`
	Kind      string         `json:"kind"`
	Text      string         `json:"text"`
	Actions   []outboxAction `json:"actions"`
	// IdempotencyKey names the logical delivery (card, report, closing
	// notice); a re-sent message carries the same key.
	IdempotencyKey string    `json:"idempotency_key"`
	SentAt         time.Time `json:"sent_at"`
	// Card and Report are the structured content of an approval card and
	// a task report; only the fields the CLI checks are decoded.
	Card   *outboxCard   `json:"card"`
	Report *outboxReport `json:"report"`
}

// meetingSlot is a proposed or scheduled meeting.
type meetingSlot struct {
	Title string    `json:"title"`
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

// outboxCard is the part of an approval card the CLI checks.
type outboxCard struct {
	Meeting *meetingSlot `json:"meeting"`
}

// outboxReport is the part of a task report the CLI checks.
type outboxReport struct {
	Status   string       `json:"status"`
	Meeting  *meetingSlot `json:"meeting"`
	Outcomes []string     `json:"outcomes"`
}

// proposedMeeting returns the meeting slot an approval card proposes, or nil.
func (m outboxMessage) proposedMeeting() *meetingSlot {
	if m.Card == nil {
		return nil
	}
	return m.Card.Meeting
}

func (m outboxMessage) action(kind string) (outboxAction, bool) {
	for _, a := range m.Actions {
		if a.Type == kind {
			return a, true
		}
	}
	return outboxAction{}, false
}

func (m outboxMessage) revision() int {
	if len(m.Actions) > 0 {
		return m.Actions[0].Revision
	}
	return 0
}

func latestCard(msgs []outboxMessage) *outboxMessage {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Kind == kindApprovalCard {
			return &msgs[i]
		}
	}
	return nil
}

type outboxResponse struct {
	Messages []outboxMessage `json:"messages"`
	LastSeq  int64           `json:"last_seq"`
}

// client is a minimal HTTP client for the mock channel endpoints.
type client struct {
	base  string
	token string
	http  *http.Client
	// refusedHint is added to the error when the server refuses the
	// connection (see appPortHint).
	refusedHint string
}

func newClient(base, token string) *client {
	return &client{
		base:  strings.TrimRight(base, "/"),
		token: token,
		// Long-polls wait up to 30s server-side; leave headroom.
		http: &http.Client{Timeout: 45 * time.Second},
	}
}

func (c *client) do(ctx context.Context, method, path string, body any) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set(tokenHeader, c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if c.refusedHint != "" && errors.Is(err, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("無法連線到 %s（服務啟動了嗎？）：%w\n%s", c.base, err, c.refusedHint)
		}
		return nil, fmt.Errorf("無法連線到 %s（服務啟動了嗎？）：%w", c.base, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return nil, fmt.Errorf("%s %s：未授權（請用 -token 或 MOCK_CHANNEL_TOKEN 提供權杖）", method, path)
	case resp.StatusCode == http.StatusNotFound:
		return nil, fmt.Errorf("%s %s：404，%s", method, path, mockChannelOffHint)
	case resp.StatusCode >= 300:
		return nil, fmt.Errorf("%s %s：HTTP %d %s", method, path, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return raw, nil
}

// mockChannelOffHint explains a 404 from the mock routes: the server runs
// without the mock channel. It is off by default when LINE is configured
// (.env holds LINE credentials) or APP_ENV=production, and turning it on next
// to LINE also needs a token, so "set MOCK_CHANNEL_ENABLED=true" alone is not
// enough.
const mockChannelOffHint = "伺服器沒有啟用 mock channel：.env 設定了 LINE（LINE_CHANNEL_SECRET / LINE_CHANNEL_ACCESS_TOKEN）" +
	"或 APP_ENV=production 時預設關閉。\n" +
	"  ・離線測試：停掉伺服器改用 make run-offline（會忽略 LINE 設定並強制開啟 mock channel），再執行一次；\n" +
	"  ・要和 LINE 同時使用：伺服器設定 MOCK_CHANNEL_ENABLED=true 加上 MOCK_CHANNEL_TOKEN，mockcli 用同一個權杖（-token 或 MOCK_CHANNEL_TOKEN）。"

// sendText posts a text (or simulated voice) message from user.
func (c *client) sendText(ctx context.Context, user, text string, voice bool) error {
	ev := map[string]any{"user_id": user, "type": "text", "text": text}
	if voice {
		ev["type"] = "voice"
	}
	_, err := c.do(ctx, http.MethodPost, "/webhooks/mock", ev)
	return err
}

// click posts a card-button click by user.
func (c *client) click(ctx context.Context, user string, a outboxAction, comment string) error {
	ev := map[string]any{"user_id": user, "type": "action", "action_data": a.Data}
	if a.Data == "" {
		delete(ev, "action_data")
		ev["action"] = map[string]any{"type": a.Type, "task_id": a.TaskID, "revision": a.Revision}
	}
	if comment != "" {
		ev["comment"] = comment
	}
	_, err := c.do(ctx, http.MethodPost, "/webhooks/mock", ev)
	return err
}

// outbox lists messages for user (all users when empty) with Seq > after,
// long-polling up to waitSeconds for the first one.
func (c *client) outbox(ctx context.Context, user string, after int64, waitSeconds int) ([]outboxMessage, int64, error) {
	q := url.Values{}
	if user != "" {
		q.Set("user_id", user)
	}
	q.Set("after", strconv.FormatInt(after, 10))
	if waitSeconds > 0 {
		q.Set("wait", strconv.Itoa(min(waitSeconds, 30)))
	}
	raw, err := c.do(ctx, http.MethodGet, "/mock/outbox?"+q.Encode(), nil)
	if err != nil {
		return nil, 0, err
	}
	var out outboxResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, 0, fmt.Errorf("無法解析 outbox 回應：%w", err)
	}
	return out.Messages, out.LastSeq, nil
}

// lastSeq returns the newest sequence number, i.e. "now" in the outbox.
func (c *client) lastSeq(ctx context.Context) (int64, error) {
	_, last, err := c.outbox(ctx, "", 1<<62, 0)
	return last, err
}

// waitFor blocks until a message for user after the given sequence satisfies
// match, or timeout elapses. Messages that do not match are skipped.
func (c *client) waitFor(ctx context.Context, user string, after int64, timeout time.Duration, match func(outboxMessage) bool) (outboxMessage, error) {
	deadline := time.Now().Add(timeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return outboxMessage{}, fmt.Errorf("等待 %s 的訊息逾時（%s）", user, timeout)
		}
		msgs, _, err := c.outbox(ctx, user, after, max(1, int(min(remaining, 25*time.Second).Seconds())))
		if err != nil {
			return outboxMessage{}, err
		}
		for _, m := range msgs {
			after = m.Seq
			if match == nil || match(m) {
				return m, nil
			}
		}
	}
}
