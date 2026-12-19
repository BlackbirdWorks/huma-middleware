package tracing

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
)

// respWriter is the response writer that the instrumentation hands to the handler when something needs the status or
// the size of the response. It forwards everything and notes the first final status and the bytes written.
//
// The optional interfaces of the writer it wraps are kept like this, as every other wrapper of the library does:
// FlushError is always there, for [http.ResponseController] (it falls back to what the wrapped writer can do), Unwrap
// gives [http.ResponseController] the writer below, and [http.Hijacker] and [io.ReaderFrom] are there exactly when
// the wrapped writer has them (wrapWriter returns one of four types), so a type assertion on the wrapper gives the
// answer it gives on the writer below. [http.Pusher] and [http.CloseNotifier] are not kept: both are deprecated, and
// the writer of the logging layer below this one does not keep them either.
type respWriter struct {
	http.ResponseWriter

	written int64
	status  int
	// wrote is true once a final status was seen.
	wrote bool
}

// hijackWriter is the writer given out when the wrapped writer is an [http.Hijacker].
type hijackWriter struct{ *respWriter }

// Hijack implements [http.Hijacker]. wrapWriter only returns this type when the wrapped writer has Hijack.
func (w hijackWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) { return w.hijack() }

// readFromWriter is the writer given out when the wrapped writer is an [io.ReaderFrom].
type readFromWriter struct{ *respWriter }

// ReadFrom implements [io.ReaderFrom] and keeps the sendfile path of [io.Copy] and [http.ServeContent].
func (w readFromWriter) ReadFrom(src io.Reader) (int64, error) { return w.readFrom(src) }

// hijackReadFromWriter is the writer given out when the wrapped writer is both.
type hijackReadFromWriter struct{ *respWriter }

// Hijack implements [http.Hijacker].
func (w hijackReadFromWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) { return w.hijack() }

// ReadFrom implements [io.ReaderFrom].
func (w hijackReadFromWriter) ReadFrom(src io.Reader) (int64, error) { return w.readFrom(src) }

// wrapWriter wraps w and returns the wrapper to read the result from, and the writer to give to the handler.
func wrapWriter(w http.ResponseWriter) (*respWriter, http.ResponseWriter) {
	rw := &respWriter{ResponseWriter: w, status: http.StatusOK}
	_, hijacker := w.(http.Hijacker)
	_, readerFrom := w.(io.ReaderFrom)
	switch {
	case hijacker && readerFrom:
		return rw, hijackReadFromWriter{rw}
	case hijacker:
		return rw, hijackWriter{rw}
	case readerFrom:
		return rw, readFromWriter{rw}
	}

	return rw, rw
}

// hijack hands the connection over; the types that call it have a wrapped writer that is a Hijacker.
func (w *respWriter) hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, _ := w.ResponseWriter.(http.Hijacker)

	return h.Hijack() //nolint:wrapcheck // the writer's own error
}

// sniffLen is the prefix that net/http copies through Write before it hands the rest to its own ReadFrom.
const sniffLen = 512

// readFrom copies src through the wrapped writer, which is an [io.ReaderFrom] for the types that call it.
//
// Until a final status was seen, a prefix goes through the tracking Write first, as net/http does itself (and as the
// otelhttp wrapper does): the response is marked as started with the first byte, so that a status that the source sets
// while the copy runs is not recorded when net/http ignores it, and an empty copy leaves the response unstarted.
func (w *respWriter) readFrom(src io.Reader) (int64, error) {
	var prefix int64
	if !w.wrote {
		var err error
		prefix, err = io.Copy(w, io.LimitReader(src, sniffLen))
		if err != nil || prefix < sniffLen {
			return prefix, err //nolint:wrapcheck // the writer's own error
		}
	}
	rf, _ := w.ResponseWriter.(io.ReaderFrom)
	n, err := rf.ReadFrom(src)
	w.written += n

	return prefix + n, err //nolint:wrapcheck // the writer's own error
}

// Unwrap returns the wrapped writer, for [http.ResponseController].
func (w *respWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// WriteHeader implements [http.ResponseWriter]. The first status that is not informational is the one of the
// response (101 is final).
func (w *respWriter) WriteHeader(code int) {
	if !w.wrote && (code < 100 || code > 199 || code == http.StatusSwitchingProtocols) {
		w.wrote, w.status = true, code
	}
	w.ResponseWriter.WriteHeader(code)
}

// Write implements [http.ResponseWriter].
func (w *respWriter) Write(p []byte) (int, error) {
	w.wrote = true
	n, err := w.ResponseWriter.Write(p)
	w.written += int64(n)

	return n, err
}

// FlushError flushes the wrapped writer, or what it wraps, and says when none can.
func (w *respWriter) FlushError() error {
	err := http.NewResponseController(w.ResponseWriter).Flush()
	// A flush that nothing supports sends nothing: the response has not started, and a status set later is the one the
	// client gets. Anything else (a flush that went out, a failure) may have sent the headers.
	if !errors.Is(err, http.ErrNotSupported) {
		w.wrote = true
	}

	return err //nolint:wrapcheck // the writer's own error
}

// bodyCounter counts the bytes read from a request body.
type bodyCounter struct {
	io.ReadCloser

	read int64
}

// Read implements [io.Reader].
func (b *bodyCounter) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.read += int64(n)

	return n, err
}
