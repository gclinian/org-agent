package domain

import "time"

// ConversationTurn is one message exchanged between a supervisor and their
// own agent: what the supervisor wrote (ChatRoleUser) or what the agent
// answered (ChatRoleAssistant). Turns are persisted so that an answer to the
// agent's question ("which 美玲 do you mean?") is understood in context by
// whichever replica receives it.
type ConversationTurn struct {
	ID         int64     `json:"id"`
	EmployeeID string    `json:"employee_id"`
	Role       ChatRole  `json:"role"`
	Content    string    `json:"content"`
	At         time.Time `json:"at"`
}
