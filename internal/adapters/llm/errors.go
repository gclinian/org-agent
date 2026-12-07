package llm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// maxErrorBody is how much of a failed response body APIError keeps.
const maxErrorBody = 2048

// APIError is an error response from the provider: a non-2xx status, or a
// 2xx response whose body carries an error object.
type APIError struct {
	// StatusCode is the HTTP status of the response.
	StatusCode int
	// Type, Code and Message come from the {"error":{...}} envelope when the
	// provider sent one. Code is rendered as text even when numeric.
	Type    string
	Code    string
	Message string
	// Body is the raw response body, truncated to about 2 KB.
	Body string
}

// Error implements error.
func (e *APIError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "llm: API error (HTTP %d", e.StatusCode)
	if e.Type != "" {
		b.WriteString(", type " + e.Type)
	}
	if e.Code != "" {
		b.WriteString(", code " + e.Code)
	}
	b.WriteString(")")
	if e.Message != "" {
		b.WriteString(": " + e.Message)
	}
	return b.String()
}

// Retryable reports whether the request that produced e may succeed if sent
// again: HTTP 408, 409, 425, 429 and 5xx.
func (e *APIError) Retryable() bool {
	return retryableStatus(e.StatusCode)
}

func retryableStatus(code int) bool {
	switch {
	case code == 408, code == 409, code == 425, code == 429:
		return true
	case code >= 500 && code <= 599:
		return true
	default:
		return false
	}
}

// errorEnvelope is the standard {"error":{...}} body. Gemini wraps it in a
// one-element array and uses "status" where OpenAI uses "type".
type errorEnvelope struct {
	Error *struct {
		Message string          `json:"message"`
		Type    string          `json:"type"`
		Status  string          `json:"status"`
		Code    json.RawMessage `json:"code"`
	} `json:"error"`
}

// parseErrorEnvelope extracts the error object from body. ok is false when
// body has no recognisable error object.
func parseErrorEnvelope(body []byte) (typ, code, msg string, ok bool) {
	trimmed := bytes.TrimSpace(body)
	var env errorEnvelope
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var arr []errorEnvelope
		if json.Unmarshal(trimmed, &arr) != nil || len(arr) == 0 {
			return "", "", "", false
		}
		env = arr[0]
	} else if json.Unmarshal(trimmed, &env) != nil {
		return "", "", "", false
	}
	if env.Error == nil {
		return "", "", "", false
	}
	typ = env.Error.Type
	if typ == "" {
		typ = env.Error.Status
	}
	return typ, rawToText(env.Error.Code), env.Error.Message, true
}

// rawToText renders a JSON string or number as plain text; null and other
// shapes become their compact JSON text (null becomes "").
func rawToText(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		return n.String()
	}
	return string(raw)
}

// newAPIError builds an APIError from a response.
func newAPIError(status int, body []byte) *APIError {
	e := &APIError{StatusCode: status, Body: truncateBody(body)}
	if typ, code, msg, ok := parseErrorEnvelope(body); ok {
		e.Type, e.Code, e.Message = typ, code, msg
	}
	return e
}

func truncateBody(body []byte) string {
	if len(body) <= maxErrorBody {
		return strings.ToValidUTF8(string(body), "�")
	}
	cut := maxErrorBody
	for cut > 0 && !utf8.RuneStart(body[cut]) {
		cut--
	}
	return strings.ToValidUTF8(string(body[:cut]), "�") + "…(truncated " + strconv.Itoa(len(body)-cut) + " bytes)"
}
