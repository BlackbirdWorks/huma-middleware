// Package startwriter notes whether the response of an [http.ResponseWriter] has started, for the middleware that must
// not write a second response (recovery) or must not claim a status the client never got (tracing).
//
// The writer is not safe for concurrent use: like an [http.ResponseWriter], it must not be used by a handler goroutine
// that outlives the handler, and the started flag is a plain bool.
package startwriter

import (
	"bufio"
	"io"
	"net"
	"net/http"
)

// Interim reports whether the status is informational (103 Early Hints): not the final one.
// 101 Switching Protocols ends the exchange and is final.
func Interim(code int) bool {
	return code >= http.StatusContinue && code < http.StatusOK && code != http.StatusSwitchingProtocols
}

// Wrap returns a writer that behaves as w and a function that reports whether the response has started: a final
// status, a body write, a flush, a [io.ReaderFrom] copy or a hijack. The writer is an [http.Hijacker] exactly when w
// is, and an [io.ReaderFrom] exactly when w is (so that [io.Copy] and [http.ServeContent] keep the sendfile path), so
// that a direct assertion on it gives the same answer as on w; flushing and the other optional capabilities are
// reachable through [http.ResponseController] (Unwrap).
func Wrap(w http.ResponseWriter) (http.ResponseWriter, func() bool) {
	tw := &writer{ResponseWriter: w}
	_, hij := w.(http.Hijacker)
	_, rf := w.(io.ReaderFrom)
	switch {
	case hij && rf:
		return hijackReaderFrom{tw}, tw.started
	case hij:
		return hijacker{tw}, tw.started
	case rf:
		return readerFrom{tw}, tw.started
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

// hijack hands the connection over, noting that the response started.
func (w *writer) hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.wrote = true

	return http.NewResponseController(w.ResponseWriter).Hijack() //nolint:wrapcheck // the writer's own error
}

// readFrom copies src through the underlying [io.ReaderFrom], noting that the response started.
func (w *writer) readFrom(src io.Reader) (int64, error) {
	w.wrote = true

	// Wrap only hands this out when the underlying writer is an io.ReaderFrom.
	rf, _ := w.ResponseWriter.(io.ReaderFrom)

	return rf.ReadFrom(src) //nolint:wrapcheck // the writer's own error
}

// hijacker is the writer given out when the underlying writer is an [http.Hijacker].
type hijacker struct {
	*writer
}

// Hijack lets handlers take over the connection (upgrades).
func (w hijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) { return w.hijack() }

// readerFrom is the writer given out when the underlying writer is an [io.ReaderFrom].
type readerFrom struct {
	*writer
}

// ReadFrom keeps the sendfile path of [io.Copy] and [http.ServeContent].
func (w readerFrom) ReadFrom(src io.Reader) (int64, error) { return w.readFrom(src) }

// hijackReaderFrom is the writer given out when the underlying writer is both.
type hijackReaderFrom struct {
	*writer
}

// Hijack lets handlers take over the connection (upgrades).
func (w hijackReaderFrom) Hijack() (net.Conn, *bufio.ReadWriter, error) { return w.hijack() }

// ReadFrom keeps the sendfile path of [io.Copy] and [http.ServeContent].
func (w hijackReaderFrom) ReadFrom(src io.Reader) (int64, error) { return w.readFrom(src) }
