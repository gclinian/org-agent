// Package tools holds the tool registry and the built-in tools agents call:
// crm_search_quotes, calendar_find_free_slots and calendar_create_meeting.
//
// The built-in tools wrap the ports.CRMGateway and ports.CalendarGateway and
// speak the wire contracts declared in package ports. External tool sources
// (for example an MCP server) plug in through ports.ToolProvider and
// Registry.RegisterProvider.
//
// Dependency rule: this package may import the standard library,
// internal/domain and internal/ports only.
package tools
