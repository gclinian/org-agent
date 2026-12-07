// Package ports declares every interface the core (domain, agent, service)
// uses to reach the outside world, and that the outside world uses to drive
// the core. Adapters under internal/adapters implement them.
//
// Dependency rule: this package may import the standard library and
// internal/domain only.
package ports
