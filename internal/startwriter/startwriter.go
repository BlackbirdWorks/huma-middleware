// Package startwriter notes whether the response of an [http.ResponseWriter] has started, for the middleware that must
// not write a second response (recovery) or must not claim a status the client never got (tracing).
//
// The writer is not safe for concurrent use: like an [http.ResponseWriter], it must not be used by a handler goroutine
// that outlives the handler, and the started flag is a plain bool.
package startwriter

import (
	"bufio"
	"errors"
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
	s := &Slot{}

	return s.Wrap(w), s.Started
}

// Slot is the storage of one wrapper. Wrap allocates one; a request state that is allocated anyway can hold one by
// value and hand it out once with [Slot.Wrap], so that the wrapper costs no allocation of its own. A slot is for one
// request and one wrapper: it is never reused, because the handler can keep the writer it was given.
type Slot struct {
	w writer
}

// Wrap makes the slot the wrapper of w, and returns the writer to hand on. It is called once for a slot.
func (s *Slot) Wrap(w http.ResponseWriter) http.ResponseWriter {
	tw := &s.w
	tw.ResponseWriter = w
	_, hij := w.(http.Hijacker)
	_, rf := w.(io.ReaderFrom)
	switch {
	case hij && rf:
		return hijackReaderFrom{tw}
	case hij:
		return hijacker{tw}
	case rf:
		return readerFrom{tw}
	}

	return tw
}

// Started reports whether the response has started.
func (s *Slot) Started() bool { return s.w.wrote }

// Hijacked returns the connection the handler took over through the wrapper, or nil when it did not (or could not).
func (s *Slot) Hijacked() net.Conn { return s.w.conn }

// writer remembers whether the response was started.
type writer struct {
	http.ResponseWriter

	conn  net.Conn // the connection after a successful hijack
	wrote bool
}

func (w *writer) WriteHeader(code int) {
	// The writer behind takes the status first: net/http panics for a code outside 100 to 999, and a response that was
	// refused is not one that started.
	w.ResponseWriter.WriteHeader(code)

	// An informational status (103 Early Hints) does not start the final response.
	w.wrote = w.wrote || !Interim(code)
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
	// A flush the writer does not support sends nothing: the response has not started. Anything else (a flush that
	// went out, a failure, a panic of the writer midway) may have sent the headers.
	unsupported := false
	defer func() { w.wrote = w.wrote || !unsupported }()

	err := http.NewResponseController(w.ResponseWriter).Flush()
	unsupported = errors.Is(err, http.ErrNotSupported)

	return err //nolint:wrapcheck // the writer's own error
}

// Unwrap exposes the underlying writer to [http.ResponseController].
func (w *writer) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// hijack hands the connection over, noting that the response started.
func (w *writer) hijack() (net.Conn, *bufio.ReadWriter, error) {
	// A hijack that failed (HTTP/2 has none) sent nothing: the response has not started. A panic of the writer midway
	// may have taken the connection.
	failed := false
	defer func() { w.wrote = w.wrote || !failed }()

	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	failed = err != nil
	if err == nil {
		w.conn = conn
	}

	return conn, rw, err //nolint:wrapcheck // the writer's own error
}

// readFrom copies src through the underlying [io.ReaderFrom], noting that the response started.
func (w *writer) readFrom(src io.Reader) (int64, error) {
	// Wrap only hands this out when the underlying writer is an io.ReaderFrom.
	rf, _ := w.ResponseWriter.(io.ReaderFrom)

	// An empty copy sends nothing on the writer of net/http: the response has not started. Anything else (bytes sent, an
	// error, a panic of the source or the writer midway) may have sent the headers.
	empty := false
	defer func() { w.wrote = w.wrote || !empty }()

	n, err := rf.ReadFrom(src)
	empty = n == 0 && err == nil

	return n, err //nolint:wrapcheck // the writer's own error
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
