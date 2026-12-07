//go:build !race

package llm

// raceEnabled reports whether the race detector is on; it changes how
// allocations are counted, so memory-bound tests skip themselves.
const raceEnabled = false
