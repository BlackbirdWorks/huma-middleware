// Package startwriter notes whether the response of an [http.ResponseWriter] has started, for the middleware that must
// not write a second response (recovery) or must not claim a status the client never got (tracing).
package startwriter

import (
	"bufio"
	"net"
	"net/http"
)

// Interim reports whether the status is informational (103 Early Hints): not the final one.
// 101 Switching Protocols ends the exchange and is final.
func Interim(code int) bool {
	return code >= http.StatusContinue && code < http.StatusOK && code != http.StatusSwitchingProtocols
}

// Wrap returns a writer that behaves as w and a function that reports whether the response has started: a final
// status, a body write, a flush or a hijack. The writer is an [http.Hijacker] exactly when w is, so that a direct
// assertion on it gives the same answer as on w; flushing and the other optional capabilities are reachable through
// [http.ResponseController] (Unwrap).
func Wrap(w http.ResponseWriter) (http.ResponseWriter, func() bool) {
	tw := &writer{ResponseWriter: w}
	if _, ok := w.(http.Hijacker); ok {
		return hijacker{tw}, tw.started
	}

	return tw, tw.started
}

// writer remembers whether the response was started.
type writer struct {
	http.ResponseWriter

	wrote bool
}

func (w *writer) started() bool { return w.wrote }

func (w *writer) WriteHeader(code int) {
	// An informational status (103 Early Hints) does not start the final response.
	w.wrote = w.wrote || !Interim(code)
	w.ResponseWriter.WriteHeader(code)
}

func (w *writer) Write(p []byte) (int, error) {
	w.wrote = true

	return w.ResponseWriter.Write(p) //nolint:wrapcheck // transparent pass-through of the response writer error
}

// Flush keeps streaming responses working.
func (w *writer) Flush() { _ = w.FlushError() }

// FlushError flushes the response, noting that it started, and returns what the
// underlying writer reports, for [http.ResponseController].
func (w *writer) FlushError() error {
	w.wrote = true

	return http.NewResponseController(w.ResponseWriter).Flush() //nolint:wrapcheck // the writer's own error
}

// Unwrap exposes the underlying writer to [http.ResponseController].
func (w *writer) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// hijacker is the writer given out when the underlying writer is an [http.Hijacker].
type hijacker struct {
	*writer
}

// Hijack lets handlers take over the connection (upgrades).
func (w hijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.wrote = true

	return http.NewResponseController(w.ResponseWriter).Hijack() //nolint:wrapcheck // the writer's own error
}
