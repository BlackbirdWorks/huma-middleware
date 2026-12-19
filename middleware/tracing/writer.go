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
// http.Hijacker is only on the type that wrapWriter returns when the wrapped writer has it, so a type assertion on the
// wrapper says the truth. http.Pusher is not kept: HTTP/2 server push is deprecated, and the writer of the logging
// layer below this one does not keep it either.
type respWriter struct {
	http.ResponseWriter
	written int64
	status  int
	// wrote is true once a final status was seen.
	wrote bool
}

type hijackWriter struct{ respWriter }

// Hijack implements [http.Hijacker]. wrapWriter only returns this type when the wrapped writer has Hijack.
func (w *hijackWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, _ := w.ResponseWriter.(http.Hijacker)

	return h.Hijack()
}

// wrapWriter wraps w and returns the wrapper to read the result from, and the writer to give to the handler.
func wrapWriter(w http.ResponseWriter) (*respWriter, http.ResponseWriter) {
	if _, ok := w.(http.Hijacker); ok {
		x := &hijackWriter{respWriter{ResponseWriter: w, status: http.StatusOK}}

		return &x.respWriter, x
	}
	x := &respWriter{ResponseWriter: w, status: http.StatusOK}

	return x, x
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
