package line

import (
	"context"
	"sync"
	"time"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// Bounds of the per-adapter memory of recent voice transcriptions.
const (
	// voiceCacheTTL is how long a transcription is remembered. LINE does not
	// disclose its redelivery schedule, so this only needs to cover the
	// redeliveries that follow a slow webhook response.
	voiceCacheTTL = 10 * time.Minute
	// voiceCacheSize caps the remembered entries; the oldest go first.
	voiceCacheSize = 512
)

// voiceResult is what converting one voice message produced: the fields
// convertAudio sets on the event.
type voiceResult struct {
	kind        domain.EventKind
	text        string
	transcribed bool
	notice      string
}

// voiceEntry is one remembered voice message. done is closed once result
// is final, or once the owner gave the entry up (released) without one.
type voiceEntry struct {
	id       string
	expires  time.Time
	done     chan struct{}
	result   voiceResult
	released bool
}

// waitOutcome is how waiting on a voiceEntry ended.
type waitOutcome int

const (
	// waitDone: the owner published a result.
	waitDone waitOutcome = iota
	// waitReleased: the owner gave up without a result (it panicked or
	// returned early); the waiter should claim the event again.
	waitReleased
	// waitTimedOut: the waiter's context ended first.
	waitTimedOut
)

// voiceCache remembers, per webhook event ID, the voice messages this
// process is transcribing or has recently transcribed.
//
// LINE redelivers a webhook it considers failed, and a voice webhook is slow
// by nature because it is transcribed inside ParseWebhook, so a redelivery
// of a message that is already being (or has been) transcribed is likely.
// The cache lets the redelivered event reuse that work instead of paying for
// a second download and transcription.
//
// It is purely an optimisation: it is in memory, per process and bounded,
// so a redelivery that reaches another replica or arrives after a restart
// or eviction is simply transcribed again. Correctness never depends on it:
// the core's durable inbox de-duplicates events by ID. A redelivery is
// answered with the remembered result rather than dropped, so an event whose
// first delivery failed before reaching the inbox is not lost.
type voiceCache struct {
	ttl   time.Duration
	size  int
	clock ports.Clock

	mu      sync.Mutex
	entries map[string]*voiceEntry
	order   []*voiceEntry // insertion order, oldest first
}

func newVoiceCache(ttl time.Duration, size int, clock ports.Clock) *voiceCache {
	return &voiceCache{ttl: ttl, size: size, clock: clock, entries: make(map[string]*voiceEntry)}
}

// claim returns the live entry for id. owner is true when the caller created
// it and must call finish, or release when it cannot produce a result;
// otherwise another call owns it and the caller may wait on it. An empty id is never remembered: claim then returns a private
// entry with owner true.
func (c *voiceCache) claim(id string) (entry *voiceEntry, owner bool) {
	now := c.clock.Now()
	if id == "" {
		return &voiceEntry{done: make(chan struct{})}, true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evictLocked(now)
	if e, ok := c.entries[id]; ok {
		return e, false
	}
	e := &voiceEntry{id: id, expires: now.Add(c.ttl), done: make(chan struct{})}
	c.entries[id] = e
	c.order = append(c.order, e)
	return e, true
}

// finish publishes the owner's result and wakes every waiter.
func (c *voiceCache) finish(e *voiceEntry, r voiceResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e.result = r
	close(e.done)
}

// release gives up an entry its owner could not finish: it is forgotten,
// so the next claim of the same ID starts afresh, and its waiters are woken
// with waitReleased so that they transcribe for themselves. It is a no-op
// on an entry that is already final or released.
func (c *voiceCache) release(e *voiceEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	select {
	case <-e.done:
		return
	default:
	}
	e.released = true
	if c.entries[e.id] == e {
		delete(c.entries, e.id)
	}
	for i, o := range c.order {
		if o == e {
			c.order = append(c.order[:i:i], c.order[i+1:]...)
			break
		}
	}
	close(e.done)
}

// wait blocks until e is final or released, or ctx ends.
func (c *voiceCache) wait(ctx context.Context, e *voiceEntry) (voiceResult, waitOutcome) {
	select {
	case <-e.done:
		c.mu.Lock()
		defer c.mu.Unlock()
		if e.released {
			return voiceResult{}, waitReleased
		}
		return e.result, waitDone
	case <-ctx.Done():
		return voiceResult{}, waitTimedOut
	}
}

// evictLocked drops expired entries and, beyond size, the oldest ones. An
// evicted entry that is still in progress stays valid for its waiters.
func (c *voiceCache) evictLocked(now time.Time) {
	drop := 0
	for drop < len(c.order) {
		e := c.order[drop]
		if !now.After(e.expires) && len(c.order)-drop < c.size {
			break
		}
		if c.entries[e.id] == e {
			delete(c.entries, e.id)
		}
		drop++
	}
	if drop > 0 {
		c.order = append(c.order[:0:0], c.order[drop:]...)
	}
}

// len reports the number of remembered entries (tests).
func (c *voiceCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}
