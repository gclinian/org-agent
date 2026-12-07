// Package mock is a fully functional ChannelAdapter with no external
// platform behind it. Inbound "platform" events are plain JSON posted to the
// webhook, and everything the bot sends lands in an in-memory outbox that
// tests inspect directly and other processes read through OutboxHandler.
//
// It serves two audiences: automated tests that drive the whole product end
// to end, and developers who want to try the product with curl or a CLI
// before a real chat platform such as LINE is configured.
package mock

import (
	"crypto/subtle"
	"log/slog"
	"net/http"
	"sync"

	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

// TokenHeader is the request header that carries Config.Token.
const TokenHeader = "X-Mock-Token"

// DefaultCapacity is the number of outbox records retained when
// Config.Capacity is not positive.
const DefaultCapacity = 1000

// Config configures an Adapter. The zero value is usable.
type Config struct {
	// Token is an optional shared secret. When set, every webhook and outbox
	// request must carry header X-Mock-Token with this value.
	Token string
	// Transcriber is used for simulated voice messages that carry audio.
	// It is optional.
	Transcriber ports.Transcriber
	// Clock stamps inbound events and outbox records. Default: ports.SystemClock{}.
	Clock ports.Clock
	// Logger receives structured logs; nil means slog.Default().
	Logger *slog.Logger
	// Capacity is the maximum number of outbox records retained overall;
	// the oldest are dropped first. Default: DefaultCapacity.
	Capacity int
}

// Adapter is the mock ChannelAdapter. It is safe for concurrent use.
type Adapter struct {
	token       []byte
	transcriber ports.Transcriber
	clock       ports.Clock
	log         *slog.Logger
	capacity    int

	mu sync.Mutex
	// records is the retained outbox, oldest first, Seq strictly increasing.
	records []Record
	// seq is the last sequence number handed out. It never goes backwards,
	// not even on Reset, so cursors held by long-polling clients stay valid.
	seq int64
	// changed is closed and replaced whenever a record is appended, waking
	// every WaitFor call without polling.
	changed chan struct{}
	// failLeft is the number of upcoming SendMessage calls that fail with failErr.
	failLeft int
	failErr  error

	// stopping is closed by Shutdown; outbox long-polls stop waiting once it is.
	stopping     chan struct{}
	shutdownOnce sync.Once

	// waitHook, when non-nil, is called by WaitFor each time it is about to
	// block. Tests set it before any concurrent use to synchronise with a
	// waiter without sleeping.
	waitHook func()
}

var _ ports.ChannelAdapter = (*Adapter)(nil)

// New returns a mock adapter configured by cfg.
func New(cfg Config) *Adapter {
	a := &Adapter{
		transcriber: cfg.Transcriber,
		clock:       cfg.Clock,
		log:         cfg.Logger,
		capacity:    cfg.Capacity,
		changed:     make(chan struct{}),
		stopping:    make(chan struct{}),
	}
	if cfg.Token != "" {
		a.token = []byte(cfg.Token)
	}
	if a.clock == nil {
		a.clock = ports.SystemClock{}
	}
	if a.log == nil {
		a.log = slog.Default()
	}
	a.log = a.log.With(slog.String("channel", string(domain.ChannelMock)))
	if a.capacity <= 0 {
		a.capacity = DefaultCapacity
	}
	return a
}

// Type implements ports.ChannelAdapter.
func (a *Adapter) Type() domain.ChannelType { return domain.ChannelMock }

// authorized reports whether r carries the configured token (always true when
// no token is configured). The comparison is constant-time.
func (a *Adapter) authorized(r *http.Request) bool {
	if len(a.token) == 0 {
		return true
	}
	return subtle.ConstantTimeCompare([]byte(r.Header.Get(TokenHeader)), a.token) == 1
}

// Shutdown ends outbox long-polls so that a graceful HTTP server shutdown is
// not held open by an idle GET /mock/outbox?wait=N: every pending long-poll
// answers at once with what it has, and later ones answer without waiting.
// The adapter keeps working otherwise (webhooks are parsed and messages are
// recorded). It is idempotent and safe for concurrent use; call it right
// before (or together with) http.Server.Shutdown.
func (a *Adapter) Shutdown() {
	a.shutdownOnce.Do(func() { close(a.stopping) })
}
