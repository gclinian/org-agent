package mock

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
)

// Record is one message the bot sent through the mock channel.
type Record struct {
	// Seq is strictly increasing from 1 over the adapter's lifetime.
	Seq       int64
	Recipient string
	Message   domain.OutboundMessage
	// Text is Message.PlainText().
	Text string
	// IdempotencyKey is Message.IdempotencyKey, the name of the logical
	// delivery ("" when the sender set none). The mock channel keeps every
	// send, even one repeating a key, so tests can assert both that a
	// retried delivery re-used its key and how many copies were sent.
	IdempotencyKey string
	SentAt         time.Time
}

// SendMessage implements ports.ChannelAdapter: it appends a Record to the
// outbox. While FailNext is armed it returns the configured error instead
// and records nothing. msg.IdempotencyKey is recorded but deliberately not
// used for de-duplication, which makes duplicate deliveries visible.
func (a *Adapter) SendMessage(ctx context.Context, recipientExternalID string, msg domain.OutboundMessage) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("mock send: %w", err)
	}
	if recipientExternalID == "" {
		return errors.New("mock send: empty recipient")
	}
	rec := Record{
		Recipient:      recipientExternalID,
		Message:        cloneMessage(msg),
		Text:           msg.PlainText(),
		IdempotencyKey: msg.IdempotencyKey,
		SentAt:         a.clock.Now(),
	}

	a.mu.Lock()
	if a.failLeft > 0 {
		a.failLeft--
		err := a.failErr
		a.mu.Unlock()
		a.log.Info("mock send failed on purpose",
			slog.String("recipient", recipientExternalID), slog.String("kind", string(msg.Kind)))
		return err
	}
	a.seq++
	rec.Seq = a.seq
	a.records = append(a.records, rec)
	if over := len(a.records) - a.capacity; over > 0 {
		// Drop the oldest; compact once the backing array has grown well past
		// the capacity so it does not grow without bound.
		a.records = a.records[over:]
		if cap(a.records) > 2*a.capacity {
			a.records = append(make([]Record, 0, a.capacity), a.records...)
		}
	}
	close(a.changed)
	a.changed = make(chan struct{})
	a.mu.Unlock()

	a.log.Info("mock message sent",
		slog.String("recipient", recipientExternalID),
		slog.String("kind", string(msg.Kind)),
		slog.Int64("seq", rec.Seq),
		slog.String("idempotency_key", msg.IdempotencyKey))
	a.log.Debug("mock message body", slog.Int64("seq", rec.Seq), slog.String("text", rec.Text))
	return nil
}

// FailNext makes the next n SendMessage calls return err without recording
// anything. n <= 0 disarms it. A nil err is replaced by a generic error.
func (a *Adapter) FailNext(n int, err error) {
	if err == nil {
		err = errors.New("mock send: simulated delivery failure")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.failLeft = max(n, 0)
	a.failErr = err
}

// Messages returns copies of the retained records sent to recipient, oldest
// first.
func (a *Adapter) Messages(recipient string) []Record {
	return a.Since(0, recipient)
}

// All returns copies of every retained record, oldest first.
func (a *Adapter) All() []Record {
	return a.Since(0, "")
}

// Since returns copies of the retained records with Seq > afterSeq, oldest
// first. An empty recipient matches everyone.
func (a *Adapter) Since(afterSeq int64, recipient string) []Record {
	recs, _ := a.snapshot(afterSeq, recipient)
	return recs
}

// LastSeq returns the sequence number of the most recent record ever sent
// (0 before the first). It is not reset by Reset.
func (a *Adapter) LastSeq() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.seq
}

// Reset drops every retained record and disarms FailNext. Sequence numbers
// keep increasing so that cursors held by waiting clients stay valid.
func (a *Adapter) Reset() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.records = nil
	a.failLeft = 0
	a.failErr = nil
}

// WaitFor returns the first record for recipient (empty means anyone) with
// Seq > afterSeq for which match returns true; a nil match accepts any
// record. It blocks, without polling, until such a record is sent or ctx is
// done, in which case it returns ctx's error. match runs without the
// adapter's lock held, so it may call back into the adapter.
func (a *Adapter) WaitFor(ctx context.Context, recipient string, afterSeq int64, match func(Record) bool) (Record, error) {
	return a.waitFor(ctx, recipient, afterSeq, match, nil)
}

// errStopped is returned by waitFor when stop is closed before a match.
var errStopped = errors.New("mock wait for message: stopped")

// waitFor is WaitFor that also gives up with errStopped once stop (which
// may be nil) is closed.
func (a *Adapter) waitFor(ctx context.Context, recipient string, afterSeq int64, match func(Record) bool, stop <-chan struct{}) (Record, error) {
	for {
		a.mu.Lock()
		candidates := a.collect(afterSeq, recipient)
		last, changed := a.seq, a.changed
		a.mu.Unlock()

		for _, rec := range candidates {
			if match == nil || match(rec) {
				return rec, nil
			}
		}
		// Everything up to last has been examined; only newer records can match.
		afterSeq = max(afterSeq, last)

		if a.waitHook != nil {
			a.waitHook()
		}
		select {
		case <-changed:
		case <-stop:
			return Record{}, errStopped
		case <-ctx.Done():
			return Record{}, fmt.Errorf("mock wait for message: %w", ctx.Err())
		}
	}
}

// snapshot returns copies of the matching records together with the
// current last sequence number, read atomically.
func (a *Adapter) snapshot(afterSeq int64, recipient string) ([]Record, int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.collect(afterSeq, recipient), a.seq
}

// collect returns copies of the retained records with Seq > afterSeq sent to
// recipient (empty means anyone). The caller holds a.mu.
func (a *Adapter) collect(afterSeq int64, recipient string) []Record {
	var out []Record
	for _, rec := range a.records {
		if rec.Seq <= afterSeq || (recipient != "" && rec.Recipient != recipient) {
			continue
		}
		out = append(out, cloneRecord(rec))
	}
	return out
}
