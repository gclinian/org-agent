package line

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/line/line-bot-sdk-go/v8/linebot/webhook"
)

const (
	// orderSettleDelay is how long a request with a ticket keeps holding
	// its user's later requests after ParseWebhook returned when the request
	// context gives no sign of the hand-off to the core: it was already done
	// at the return (the platform hung up; transcription is detached from
	// the request) or it can never be done. The HTTP layer accepts the
	// returned events within this time.
	orderSettleDelay = 250 * time.Millisecond
	// orderWaitMargin is added to the voice timeout to bound how long a
	// request waits for the earlier tickets of the same user, and bounds how
	// long a request with a ticket keeps holding after its return while its
	// request context is still live.
	orderWaitMargin = 5 * time.Second
)

// orderTicket stands for one webhook request that carries a voice message or
// is queued behind one (see orderGate.join). done is closed once the
// request's events have been handed to the core (or the request gave up).
type orderTicket struct {
	users []string
	done  chan struct{}
	once  sync.Once
}

// orderGate keeps each LINE user's webhook requests in the order they
// entered ParseWebhook while a voice message of that user is in flight.
//
// LINE delivers a user's messages as separate, concurrent webhook requests.
// A voice message is transcribed inside ParseWebhook, which takes seconds,
// while a text message is parsed at once, so without the gate a text typed
// right after a voice message would reach the core first. A request that
// carries a voice message takes a ticket in the queue of each of its users,
// and so does a request queued behind a ticket; a later request of such a
// user returns from ParseWebhook only once every earlier ticket of that user
// is released, i.e. once the earlier requests have been handed to the core.
// Several texts typed during one transcription are thus handed over one by
// one, in order, not all at once. Transcription itself is not serialised,
// and a user with no held request has an empty queue: a text-only request
// then takes no ticket and waits for nothing.
//
// The gate works per request because ParseWebhook returns the events of one
// request together: a webhook that carries events of several users waits for
// the earlier tickets of all of them, so another user's text in the same
// batch is held while the first user's earlier voice message is transcribed,
// and that other user's later requests are held behind it in turn.
//
// The gate lives in this process only. With several replicas behind a load
// balancer the two webhooks may reach different replicas, and the order is
// then not guaranteed.
type orderGate struct {
	settle time.Duration
	margin time.Duration
	log    *slog.Logger

	mu     sync.Mutex
	queues map[string][]*orderTicket
}

func newOrderGate(log *slog.Logger) *orderGate {
	return &orderGate{
		settle: orderSettleDelay,
		margin: orderWaitMargin,
		log:    log,
		queues: make(map[string][]*orderTicket),
	}
}

// join enters a request into the queues of users (every one-to-one sender in
// the request; voiceUsers, those whose voice it carries, are among them) and
// returns the earlier tickets it must wait for. A request that carries a
// voice message, or that has to wait for an earlier ticket, takes a ticket
// of its own in the queue of every one of its users: it is handed over late
// and as one, so each of its users' later requests has to wait for it, also
// those of a user whose own queue was empty. Requests queued behind the same
// voice message are thus handed over one after the other. release or handOff
// must be called with the ticket. A request with no voice whose users all
// have empty queues gets no ticket.
func (g *orderGate) join(users, voiceUsers []string) (earlier []*orderTicket, mine *orderTicket) {
	g.mu.Lock()
	defer g.mu.Unlock()
	seen := make(map[*orderTicket]bool)
	for _, u := range users {
		for _, t := range g.queues[u] {
			if !seen[t] {
				seen[t] = true
				earlier = append(earlier, t)
			}
		}
	}
	if len(voiceUsers) == 0 && len(earlier) == 0 {
		return nil, nil
	}
	mine = &orderTicket{users: append([]string(nil), users...), done: make(chan struct{})}
	for _, u := range mine.users {
		g.queues[u] = append(g.queues[u], mine)
	}
	return earlier, mine
}

// wait blocks until every ticket in earlier is released or deadline passes.
// Hitting the deadline is logged and the request proceeds.
func (g *orderGate) wait(ctx context.Context, earlier []*orderTicket, deadline time.Time) {
	if len(earlier) == 0 {
		return
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	for i, t := range earlier {
		select {
		case <-t.done:
		case <-timer.C:
			g.log.WarnContext(ctx, "line webhook ordering wait timed out; handing the events over without waiting for an earlier voice message",
				"pending_earlier", len(earlier)-i)
			return
		}
	}
}

// release frees t at once and removes it from the queues. A queue that
// drains is deleted. It is safe to call more than once.
func (g *orderGate) release(t *orderTicket) {
	if t == nil {
		return
	}
	t.once.Do(func() {
		close(t.done)
		g.mu.Lock()
		defer g.mu.Unlock()
		for _, u := range t.users {
			q := g.queues[u]
			for i, other := range q {
				if other == t {
					q = append(q[:i:i], q[i+1:]...)
					break
				}
			}
			if len(q) == 0 {
				delete(g.queues, u)
			} else {
				g.queues[u] = q
			}
		}
	})
}

// handOff releases t once the request whose ParseWebhook is returning has
// been handed to the core. The HTTP layer accepts the returned events and
// then returns from its handler, at which point net/http cancels reqCtx; so
// t is released when reqCtx is done (bounded by the margin, in case the
// hand-off is stuck). When reqCtx is already done or can never be done, that
// signal is useless and t is released after the settle delay instead.
func (g *orderGate) handOff(reqCtx context.Context, t *orderTicket) {
	if t == nil {
		return
	}
	done := reqCtx.Done()
	if done == nil || reqCtx.Err() != nil {
		time.AfterFunc(g.settle, func() { g.release(t) })
		return
	}
	go func() {
		timer := time.NewTimer(g.margin)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
		}
		g.release(t)
	}()
}

// queuedUsers returns the number of users with a non-empty queue (tests).
func (g *orderGate) queuedUsers() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.queues)
}

// orderUsers lists, in first-seen order, the one-to-one senders of the events
// the adapter may hand to the core, and those among them who sent a voice
// message.
func orderUsers(events []webhook.EventInterface) (users, voiceUsers []string) {
	seen := make(map[string]bool)
	voice := make(map[string]bool)
	for _, raw := range events {
		var (
			src  webhook.SourceInterface
			mode webhook.EventMode
			msg  webhook.MessageContentInterface
		)
		switch e := raw.(type) {
		case webhook.MessageEvent:
			src, mode, msg = e.Source, e.Mode, e.Message
		case webhook.PostbackEvent:
			src, mode = e.Source, e.Mode
		case webhook.FollowEvent:
			src, mode = e.Source, e.Mode
		default:
			continue
		}
		if mode == webhook.EventMode_STANDBY {
			continue
		}
		u, ok := oneToOneUserID(src)
		if !ok {
			continue
		}
		if !seen[u] {
			seen[u] = true
			users = append(users, u)
		}
		if _, isAudio := msg.(webhook.AudioMessageContent); isAudio && !voice[u] {
			voice[u] = true
			voiceUsers = append(voiceUsers, u)
		}
	}
	return users, voiceUsers
}
