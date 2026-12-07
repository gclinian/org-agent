package app

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/gclinian/org-agent/internal/ports"
)

// demoRefreshInterval is how often the background refresher checks whether
// the local date has changed. A few checks an hour keep the demo dataset at
// most this far behind midnight, and a check that finds the same date costs
// nothing.
const demoRefreshInterval = 15 * time.Minute

// demoRefresher keeps the demo dataset anchored to the current local day.
// The seed is relative to its reference day ("last quarter" quotations,
// "next week" meetings), while the tools resolve those words from the live
// clock, so a service that keeps running across midnight (and certainly
// across a week or quarter boundary) would otherwise show data that no
// longer matches.
type demoRefresher struct {
	clock  ports.Clock
	loc    *time.Location
	reseed func(ctx context.Context, today time.Time) error
	log    *slog.Logger

	mu  sync.Mutex
	day string // local date (time.DateOnly) the data was last seeded for
}

// newDemoRefresher returns a refresher whose data was last seeded for
// seededFor (zero when it was never seeded: the first check seeds it).
func newDemoRefresher(clock ports.Clock, loc *time.Location, reseed func(context.Context, time.Time) error, seededFor time.Time, log *slog.Logger) *demoRefresher {
	r := &demoRefresher{clock: clock, loc: loc, reseed: reseed, log: log}
	if !seededFor.IsZero() {
		r.day = seededFor.In(loc).Format(time.DateOnly)
	}
	return r
}

// refreshIfDue re-seeds the dataset when the local date (in loc) differs
// from the day it was last seeded for, and reports whether it did. A failed
// re-seed leaves the day unchanged, so the next check tries again. Several
// replicas may do this at the same time: the storage re-seed entry points
// are safe for that.
func (r *demoRefresher) refreshIfDue(ctx context.Context) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	today := r.clock.Now().In(r.loc)
	day := today.Format(time.DateOnly)
	if day == r.day {
		return false, nil
	}
	if err := r.reseed(ctx, today); err != nil {
		return false, fmt.Errorf("refresh demo data for %s: %w", day, err)
	}
	r.log.Info("demo data refreshed for a new day", slog.String("reference_day", day), slog.String("previous_day", r.day))
	r.day = day
	return true, nil
}

// run checks every interval until ctx is done. Errors are logged; the next
// tick retries.
func (r *demoRefresher) run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if _, err := r.refreshIfDue(ctx); err != nil && ctx.Err() == nil {
			r.log.Error("demo data refresh failed; retrying at the next check", slog.Any("error", err))
		}
	}
}
