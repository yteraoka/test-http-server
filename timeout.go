package main

import (
	"context"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

// timeoutHandler wraps an http.Handler and responds with 503 Service
// Unavailable when the handler has not started writing its response within dt.
//
// It is similar to http.TimeoutHandler, but the response is forwarded to the
// client as soon as the handler starts writing or flushing, so streaming
// responses keep working instead of being buffered in memory until the handler
// returns.
type timeoutHandler struct {
	handler http.Handler
	dt      time.Duration
	body    string
}

// newTimeoutHandler returns a timeoutHandler with the given duration
func newTimeoutHandler(h http.Handler, dt time.Duration) *timeoutHandler {
	return &timeoutHandler{
		handler: h,
		dt:      dt,
		body:    "Request timed out\n",
	}
}

func (h *timeoutHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), h.dt)
	defer cancel()

	tw := &timeoutWriter{w: w, h: make(http.Header)}
	done := make(chan struct{})
	panicchan := make(chan any, 1)

	go func() {
		defer func() {
			if p := recover(); p != nil {
				panicchan <- p
			}
		}()

		h.handler.ServeHTTP(tw, r.WithContext(ctx))
		close(done)
	}()

	select {
	case p := <-panicchan:
		// Let the http.Server handle the panic as it would without the wrapper
		panic(p)
	case <-done:
		tw.mu.Lock()
		defer tw.mu.Unlock()

		// Send what the handler produced, if anything is still pending
		tw.commitLocked()
	case <-ctx.Done():
		tw.mu.Lock()
		defer tw.mu.Unlock()

		if tw.committed {
			// The response is already on its way. The server's WriteTimeout
			// closes the connection if the handler does not finish in time.
			return
		}

		log.Warn().
			Dur("timeout", h.dt).
			Str("method", r.Method).
			Str("uri", r.RequestURI).
			Msg("Handler timed out, responding with 503")

		tw.err = http.ErrHandlerTimeout
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, h.body)
	}
}

// timeoutWriter forwards the handler's response to the underlying
// ResponseWriter. Headers and status are held back until the handler writes
// its first bytes, flushes or returns, so that a timeout can still replace the
// response with a 503. From then on everything is written through directly.
type timeoutWriter struct {
	w http.ResponseWriter
	h http.Header // headers set by the handler before the response is sent

	mu          sync.Mutex
	err         error
	committed   bool // headers and status have been sent to w
	wroteHeader bool
	code        int
}

// Header implements http.ResponseWriter
func (tw *timeoutWriter) Header() http.Header {
	return tw.h
}

// WriteHeader implements http.ResponseWriter
func (tw *timeoutWriter) WriteHeader(code int) {
	tw.mu.Lock()
	defer tw.mu.Unlock()

	if tw.err != nil || tw.wroteHeader {
		return
	}

	tw.wroteHeader = true
	tw.code = code
}

// Write implements http.ResponseWriter
func (tw *timeoutWriter) Write(p []byte) (int, error) {
	tw.mu.Lock()
	defer tw.mu.Unlock()

	if tw.err != nil {
		return 0, tw.err
	}

	tw.commitLocked()

	return tw.w.Write(p)
}

// Flush implements http.Flusher
func (tw *timeoutWriter) Flush() {
	tw.mu.Lock()
	defer tw.mu.Unlock()

	if tw.err != nil {
		return
	}

	tw.commitLocked()

	if flusher, ok := tw.w.(http.Flusher); ok {
		flusher.Flush()
	}
}

// commitLocked sends the pending headers and status code to the client.
// tw.mu must be held by the caller.
func (tw *timeoutWriter) commitLocked() {
	if tw.err != nil || tw.committed {
		return
	}

	if !tw.wroteHeader {
		tw.wroteHeader = true
		tw.code = http.StatusOK
	}

	dst := tw.w.Header()
	for k, vv := range tw.h {
		dst[k] = vv
	}

	tw.w.WriteHeader(tw.code)
	tw.committed = true
}
