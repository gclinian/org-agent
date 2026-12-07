package llm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// outbound is one logical request; it is rebuilt for every attempt so the
// body can be re-sent.
type outbound struct {
	op     string // "chat" or "transcribe", for logs and errors
	url    string
	apiKey string
	// keyHeader, when set, carries apiKey verbatim instead of the
	// "Authorization: Bearer" header (Google's native API).
	keyHeader   string
	contentType string
	body        []byte
}

// response is a fully read 2xx response.
type response struct {
	status int
	body   []byte
}

// do sends req, retrying on network errors and on HTTP 408, 409, 425, 429 and
// 5xx with exponential backoff and jitter (or the server's Retry-After).
// Other non-2xx statuses fail immediately with an *APIError.
func (c *Client) do(ctx context.Context, req outbound) (*response, error) {
	var lastErr error
	for attempt := 0; ; attempt++ {
		resp, retryAfter, err := c.attempt(ctx, req)
		if err == nil {
			return resp, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("llm: %s: %w", req.op, ctxErr)
		}
		lastErr = err
		var apiErr *APIError
		if errors.As(err, &apiErr) && !apiErr.Retryable() {
			return nil, err
		}
		if attempt >= c.maxRetries {
			break
		}
		delay := c.backoff(attempt, retryAfter)
		c.log.WarnContext(ctx, "llm request failed, retrying",
			slog.String("op", req.op),
			slog.Int("attempt", attempt+1),
			slog.Duration("delay", delay),
			slog.String("error", errSummary(err)))
		if werr := c.wait(ctx, delay); werr != nil {
			return nil, fmt.Errorf("llm: %s: waiting to retry: %w", req.op, werr)
		}
	}
	return nil, fmt.Errorf("llm: %s: giving up after %d attempts: %w", req.op, c.maxRetries+1, lastErr)
}

// attempt performs one HTTP round trip bounded by c.timeout. retryAfter is
// the parsed Retry-After header of a failed response (0 when absent).
func (c *Client) attempt(ctx context.Context, req outbound) (*response, time.Duration, error) {
	actx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	hreq, err := http.NewRequestWithContext(actx, http.MethodPost, req.url, bytes.NewReader(req.body))
	if err != nil {
		return nil, 0, fmt.Errorf("llm: %s: build request: %w", req.op, err)
	}
	hreq.Header.Set("Content-Type", req.contentType)
	hreq.Header.Set("Accept", "application/json")
	hreq.Header.Set("User-Agent", "org-agent")
	switch {
	case req.apiKey == "":
	case req.keyHeader != "":
		hreq.Header.Set(req.keyHeader, req.apiKey)
	default:
		hreq.Header.Set("Authorization", "Bearer "+req.apiKey)
	}

	start := time.Now()
	hresp, err := c.http.Do(hreq)
	if err != nil {
		return nil, 0, fmt.Errorf("llm: %s: send: %w", req.op, err)
	}
	defer hresp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(hresp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, 0, fmt.Errorf("llm: %s: read response: %w", req.op, err)
	}
	c.log.DebugContext(ctx, "llm http attempt",
		slog.String("op", req.op),
		slog.Int("status", hresp.StatusCode),
		slog.Int("response_bytes", len(body)),
		slog.Duration("duration", time.Since(start)))
	if len(body) > maxResponseBytes {
		return nil, 0, fmt.Errorf("llm: %s: response body exceeds %d bytes", req.op, maxResponseBytes)
	}
	if hresp.StatusCode < 200 || hresp.StatusCode > 299 {
		return nil, parseRetryAfter(hresp.Header.Get("Retry-After")), newAPIError(hresp.StatusCode, body)
	}
	return &response{status: hresp.StatusCode, body: body}, 0, nil
}

// backoff returns the delay before retry number attempt+1. A positive
// retryAfter from the server wins; otherwise it is exponential from
// baseBackoff, capped at maxBackoff, with the upper half jittered.
func (c *Client) backoff(attempt int, retryAfter time.Duration) time.Duration {
	if retryAfter > 0 {
		return min(retryAfter, maxRetryAfter)
	}
	d := c.baseBackoff
	for i := 0; i < attempt && d < c.maxBackoff; i++ {
		d *= 2
	}
	d = min(d, c.maxBackoff)
	half := d / 2
	if half <= 0 {
		return d
	}
	return half + rand.N(half+1)
}

// parseRetryAfter reads the delay-seconds form of Retry-After. The HTTP-date
// form and malformed values yield 0 (use the normal backoff).
func parseRetryAfter(v string) time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || secs <= 0 {
		return 0
	}
	if secs > int(maxRetryAfter/time.Second) {
		return maxRetryAfter
	}
	return time.Duration(secs) * time.Second
}

// sleepCtx waits for d or until ctx is done.
func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// errSummary renders err for a log line without the response body.
func errSummary(err error) string {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return "HTTP " + strconv.Itoa(apiErr.StatusCode)
	}
	return err.Error()
}
