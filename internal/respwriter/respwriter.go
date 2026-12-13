// Package respwriter is the response writer of the access log of a plain [net/http] handler: it records the status and
// the size of the response. It is a [Slot] so that a request state that is allocated anyway can hold it by value.
package respwriter

import (
	"bufio"
	"net"
	"net/http"

	"github.com/blackbirdworks/huma-middleware/internal/startwriter"
)

// Slot is the storage of one recording writer, for one request: it is never reused, because the handler can keep the
// writer it was given.
type Slot struct {
	hj hijackWriter
	w  writer
}

// Wrap makes the slot the recording wrapper of rw, and returns the writer to hand on: an [http.Hijacker] exactly when
// rw is, so that a direct assertion on it gives the same answer as on rw. It is called once for a slot.
func (s *Slot) Wrap(rw http.ResponseWriter) http.ResponseWriter {
	s.w.ResponseWriter = rw
	if _, ok := rw.(http.Hijacker); ok {
		s.hj = hijackWriter{&s.w}

		return s.hj
	}

	return &s.w
}

// Status returns the final status sent (200 for a body written without one, 0 when nothing was sent).
func (s *Slot) Status() int { return s.w.status }

// Size returns the number of response body bytes written.
func (s *Slot) Size() int64 { return s.w.n }

// writer records the status and size of a plain handler response.
type writer struct {
	http.ResponseWriter

	n      int64
	status int
}

func (w *writer) WriteHeader(code int) {
	// Informational statuses (103 Early Hints) are not the final one.
	if w.status == 0 && !startwriter.Interim(code) {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *writer) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(p)
	w.n += int64(n)

	return n, err //nolint:wrapcheck // transparent pass-through of the response writer error
}

// Flush keeps streaming responses working.
func (w *writer) Flush() { _ = w.FlushError() }

// FlushError flushes the underlying writer and returns what it reports, so [http.ResponseController] sees the real
// result (including "not supported").
func (w *writer) FlushError() error {
	err := http.NewResponseController(w.ResponseWriter).Flush()
	if err == nil && w.status == 0 {
		w.status = http.StatusOK // a flush commits the headers with the implicit 200
	}

	return err //nolint:wrapcheck // the writer's own error
}

// hijackWriter is the writer given to handlers when the underlying writer is an [http.Hijacker], so that a direct
// w.(http.Hijacker) assertion succeeds exactly when it would have on the underlying writer.
type hijackWriter struct {
	*writer
}

// Hijack lets handlers take over the connection (upgrades).
func (w hijackWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack() //nolint:wrapcheck // the writer's own error
}

// Unwrap exposes the underlying writer to [http.ResponseController].
func (w *writer) Unwrap() http.ResponseWriter { return w.ResponseWriter }
