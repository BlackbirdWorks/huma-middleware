// Package writers has response writers for tests of the middlewares that wrap an [http.ResponseWriter]: each one
// is an [httptest.ResponseRecorder] that also offers one more of the optional interfaces of the writer of net/http
// ([http.Hijacker], [io.ReaderFrom]), so that a test can serve a wrapper from a writer that has exactly those.
package writers

import (
	"bufio"
	"io"
	"net"
	"net/http/httptest"
)

// Hijacker is a recorder that can be hijacked: Hijack records the call and returns Conn (nil by default) and Err.
type Hijacker struct {
	*httptest.ResponseRecorder

	// Conn is the connection Hijack returns.
	Conn net.Conn
	// Err is what Hijack returns.
	Err error
	// Hijacked is set by Hijack.
	Hijacked bool
}

// Hijack records the call and returns Conn and Err.
func (h *Hijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h.Hijacked = true

	return h.Conn, nil, h.Err
}

// ReaderFrom is a recorder with ReadFrom, like the writer of net/http: it copies src into the recorder.
type ReaderFrom struct {
	*httptest.ResponseRecorder
}

// ReadFrom copies src to the recorder, reading only through the [io.Reader] interface of src.
func (r ReaderFrom) ReadFrom(src io.Reader) (int64, error) {
	return io.Copy(struct{ io.Writer }{r.ResponseRecorder}, src)
}

// Both is a recorder that can be hijacked and has ReadFrom.
type Both struct {
	*Hijacker
}

// ReadFrom copies src to the recorder, reading only through the [io.Reader] interface of src.
func (b Both) ReadFrom(src io.Reader) (int64, error) {
	return io.Copy(struct{ io.Writer }{b.ResponseRecorder}, src)
}
