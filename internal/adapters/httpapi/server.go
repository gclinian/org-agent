package httpapi

import (
	"net/http"
	"time"
)

// NewServer returns an http.Server with production timeouts.
//
// The write timeout is generous on purpose: a channel adapter may transcribe
// a voice message while parsing a webhook, which takes seconds, and the mock
// channel's outbox endpoint long-polls for up to 30 seconds.
func NewServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      90 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 16,
	}
}
