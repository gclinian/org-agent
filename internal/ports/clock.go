package ports

import "time"

// Clock is the source of "now". Injecting it keeps agents, tools and the
// orchestrator deterministic under test.
type Clock interface {
	Now() time.Time
}

// SystemClock is the wall clock, reported in Location (UTC when nil).
type SystemClock struct {
	Location *time.Location
}

// Now implements Clock.
func (c SystemClock) Now() time.Time {
	if c.Location == nil {
		return time.Now().UTC()
	}
	return time.Now().In(c.Location)
}
