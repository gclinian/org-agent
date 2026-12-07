package domain

import "strings"

// Role is an employee's position in the dispatch hierarchy.
type Role string

const (
	RoleBoss    Role = "boss"
	RoleManager Role = "manager"
	RoleStaff   Role = "staff"
)

// Employee is a person in the organisation. It carries no chat-platform
// information: platform accounts live in Identity.
type Employee struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Aliases    []string `json:"aliases,omitempty"`
	Role       Role     `json:"role"`
	Title      string   `json:"title,omitempty"`
	Department string   `json:"department,omitempty"`
	Email      string   `json:"email,omitempty"`
	ManagerID  string   `json:"manager_id,omitempty"`
	Active     bool     `json:"active"`
}

// CanDispatch reports whether the employee may hand tasks to subordinates.
func (e Employee) CanDispatch() bool {
	return e.Role == RoleBoss || e.Role == RoleManager
}

// MatchesName reports whether q refers to this employee. The match is
// case-insensitive and accepts the full name, any alias, or a mention that
// contains one of them (e.g. "小明" or "王小明經理" both match 王小明 / alias 小明).
func (e Employee) MatchesName(q string) bool {
	q = normalizeName(q)
	if q == "" {
		return false
	}
	for _, c := range append([]string{e.Name}, e.Aliases...) {
		c = normalizeName(c)
		if c == "" {
			continue
		}
		if c == q || strings.Contains(q, c) {
			return true
		}
	}
	return false
}

func normalizeName(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), ""))
}

// Identity binds an employee to an account on one messaging platform.
// (channel, external_user_id) is globally unique, and an employee has at most
// one identity per channel.
type Identity struct {
	EmployeeID     string      `json:"employee_id"`
	Channel        ChannelType `json:"channel_type"`
	ExternalUserID string      `json:"external_user_id"`
}
