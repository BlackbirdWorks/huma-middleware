// Package commitwriter lets a middleware own response headers up to the moment they are sent: it calls a [Hook] with
// the header map of the response just before the headers leave (a final status, the first body byte, a flush, a copy by
// [io.ReaderFrom], a hijack) or, when the handler never writes, when the handler returns. What a handler or a later
// middleware set in between (a Vary that replaces the one of the middleware, a header it copied from another response)
// can not take the headers of the middleware away.
//
// The writer is not safe for concurrent use: like an [http.ResponseWriter], it must not be used by a handler goroutine
// that outlives the handler, and the flag is a plain bool.
package commitwriter

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"

	"github.com/blackbirdworks/huma-middleware/internal/startwriter"
)

// Hook sets and removes the headers of the middleware on the header map of a response. It is called before the headers
// leave, and again when an operation that was to send them sent nothing (a copy of no bytes, a flush the writer
// does not support, a failed hijack), so it must give the same result when it runs twice. It must not keep the map.
type Hook interface {
	Commit(h http.Header)
}

// Slot is the storage of one wrapper. Wrap allocates nothing of its own: a request state that is allocated anyway holds
// the slot by value. A slot is for one request and one wrapper: it is never reused, because the handler can keep the
// writer it was given.
type Slot struct {
	w writer
}

// Wrap makes the slot the wrapper of w with the hook, and returns the writer to hand on. The writer is an
// [http.Hijacker] exactly when w is, and an [io.ReaderFrom] exactly when w is, so that a direct assertion on it gives
// the same answer as on w (flushing and the other optional capabilities are reachable through
// [http.ResponseController]). It is called once for a slot.
func (s *Slot) Wrap(w http.ResponseWriter, hook Hook) http.ResponseWriter {
	tw := &s.w
	tw.ResponseWriter = w
	tw.hook = hook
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

// Finish commits the headers of a response that the handler did not start (it wrote nothing, or panicked): the
// headers of the middleware must be there when the server sends the implicit 200 or when a guard further out writes
// a 500. It does nothing for a response that was committed.
func (s *Slot) Finish() { s.w.commit() }

// writer commits the headers once, before the first thing that sends them.
type writer struct {
	http.ResponseWriter

	hook Hook
	done bool
}

func (w *writer) commit() {
	if !w.done {
		w.hook.Commit(w.ResponseWriter.Header())
		w.done = true
	}
}

func (w *writer) WriteHeader(code int) {
	// An interim status (103 Early Hints) is not the response: the headers are committed with the final one.
	if !startwriter.Interim(code) {
		w.commit()
	}

	w.ResponseWriter.WriteHeader(code)
}

func (w *writer) Write(p []byte) (int, error) {
	w.commit()

	return w.ResponseWriter.Write(p) //nolint:wrapcheck // transparent pass-through of the response writer error
}

// WriteString sends a string body without copying it when the writer behind takes one (net/http does).
func (w *writer) WriteString(s string) (int, error) {
	w.commit()

	return io.WriteString(
		w.ResponseWriter,
		s,
	) //nolint:wrapcheck // transparent pass-through of the response writer error
}

// Flush keeps streaming responses working.
func (w *writer) Flush() { _ = w.FlushError() }

// FlushError flushes the response after the headers were committed, and returns what the writer behind reports.
func (w *writer) FlushError() error {
	w.commit()

	err := http.NewResponseController(w.ResponseWriter).Flush()
	if errors.Is(err, http.ErrNotSupported) {
		w.done = false // nothing was sent: the headers are still the handler's to change
	}

	return err //nolint:wrapcheck // the writer's own error
}

// Unwrap exposes the underlying writer to [http.ResponseController].
func (w *writer) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *writer) hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.commit()

	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err != nil {
		w.done = false // nothing was sent: the headers are still the handler's to change
	}

	return conn, rw, err //nolint:wrapcheck // the writer's own error
}

func (w *writer) readFrom(src io.Reader) (int64, error) {
	w.commit()

	// Wrap only hands this out when the underlying writer is an io.ReaderFrom.
	rf, _ := w.ResponseWriter.(io.ReaderFrom)

	n, err := rf.ReadFrom(src)
	if n == 0 && err == nil {
		w.done = false // an empty copy sends nothing on the writer of net/http: the headers are still changeable
	}

	return n, err //nolint:wrapcheck // the writer's own error
}

type hijacker struct{ *writer }

// Hijack lets handlers take over the connection (upgrades).
func (w hijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) { return w.hijack() }

type readerFrom struct{ *writer }

// ReadFrom keeps the sendfile path of [io.Copy] and [http.ServeContent].
func (w readerFrom) ReadFrom(src io.Reader) (int64, error) { return w.readFrom(src) }

type hijackReaderFrom struct{ *writer }

// Hijack lets handlers take over the connection (upgrades).
func (w hijackReaderFrom) Hijack() (net.Conn, *bufio.ReadWriter, error) { return w.hijack() }

// ReadFrom keeps the sendfile path of [io.Copy] and [http.ServeContent].
func (w hijackReaderFrom) ReadFrom(src io.Reader) (int64, error) { return w.readFrom(src) }
