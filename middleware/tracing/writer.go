package tracing

import (
	"bufio"
	"io"
	"net"
	"net/http"
)

// respWriter is the response writer that the instrumentation hands to the handler when something needs the status or
// the size of the response. It forwards everything and notes the first final status and the bytes written.
//
// The optional interfaces of the writer it wraps are kept like this: Flush, FlushError and ReadFrom are always there
// (they fall back to what the wrapped writer can do), Unwrap gives [http.ResponseController] the writer below, and
// http.Hijacker and http.Pusher are only on the types that wrapWriter returns when the wrapped writer has them, so a
// type assertion on the wrapper says the truth.
type respWriter struct {
	http.ResponseWriter
	written int64
	status  int
	// wrote is true once a final status was seen.
	wrote bool
}

type hijackWriter struct{ respWriter }

type pushWriter struct{ respWriter }

type hijackPushWriter struct{ respWriter }

// Hijack implements [http.Hijacker].
func (w *hijackWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) { return hijack(w.ResponseWriter) }

// Hijack implements [http.Hijacker].
func (w *hijackPushWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) { return hijack(w.ResponseWriter) }

// Push implements [http.Pusher].
func (w *pushWriter) Push(target string, opts *http.PushOptions) error {
	return push(w.ResponseWriter, target, opts)
}

// Push implements [http.Pusher].
func (w *hijackPushWriter) Push(target string, opts *http.PushOptions) error {
	return push(w.ResponseWriter, target, opts)
}

// hijack calls Hijack of w. wrapWriter only returns a type with Hijack when w has it.
func hijack(w http.ResponseWriter) (net.Conn, *bufio.ReadWriter, error) {
	h, _ := w.(http.Hijacker)

	return h.Hijack()
}

// push calls Push of w. wrapWriter only returns a type with Push when w has it.
func push(w http.ResponseWriter, target string, opts *http.PushOptions) error {
	p, _ := w.(http.Pusher)

	return p.Push(target, opts)
}

// wrapWriter wraps w and returns the wrapper to read the result from, and the writer to give to the handler.
func wrapWriter(w http.ResponseWriter) (*respWriter, http.ResponseWriter) {
	_, hijacker := w.(http.Hijacker)
	_, pusher := w.(http.Pusher)
	switch {
	case hijacker && pusher:
		x := &hijackPushWriter{respWriter{ResponseWriter: w, status: http.StatusOK}}

		return &x.respWriter, x
	case hijacker:
		x := &hijackWriter{respWriter{ResponseWriter: w, status: http.StatusOK}}

		return &x.respWriter, x
	case pusher:
		x := &pushWriter{respWriter{ResponseWriter: w, status: http.StatusOK}}

		return &x.respWriter, x
	default:
		x := &respWriter{ResponseWriter: w, status: http.StatusOK}

		return x, x
	}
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

// ReadFrom implements [io.ReaderFrom]; the wrapped writer's own ReadFrom is used when it has one.
func (w *respWriter) ReadFrom(src io.Reader) (int64, error) {
	rf, ok := w.ResponseWriter.(io.ReaderFrom)
	if !ok {
		return io.Copy(writerOnly{w}, src)
	}
	n, err := rf.ReadFrom(src)
	w.written += n
	if n > 0 {
		w.wrote = true
	}

	return n, err
}

// writerOnly hides ReadFrom so io.Copy goes through Write.
type writerOnly struct{ io.Writer }

// Flush implements [http.Flusher].
func (w *respWriter) Flush() { _ = w.FlushError() }

// FlushError flushes the wrapped writer, or what it wraps, and says when none can.
func (w *respWriter) FlushError() error {
	w.wrote = true

	return http.NewResponseController(w.ResponseWriter).Flush()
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
