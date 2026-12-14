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

	// Calls, when not nil, is incremented by every call of ReadFrom, so that a test can tell that the writer under
	// test used the ReadFrom path and not a plain copy.
	Calls *int
}

// ReadFrom copies src to the recorder, reading only through the [io.Reader] interface of src: a WriteTo of src is
// not used.
func (r ReaderFrom) ReadFrom(src io.Reader) (int64, error) {
	return copyThrough(r.ResponseRecorder, src, r.Calls)
}

// Both is a recorder that can be hijacked and has ReadFrom.
type Both struct {
	*Hijacker

	// Calls, when not nil, is incremented by every call of ReadFrom.
	Calls *int
}

// ReadFrom copies src to the recorder, reading only through the [io.Reader] interface of src: a WriteTo of src is
// not used.
func (b Both) ReadFrom(src io.Reader) (int64, error) {
	return copyThrough(b.ResponseRecorder, src, b.Calls)
}

// copyThrough counts the call, then copies src to dst with neither the ReadFrom of dst nor the WriteTo of src, so
// that the bytes are read through Read.
func copyThrough(dst io.Writer, src io.Reader, calls *int) (int64, error) {
	if calls != nil {
		*calls++
	}

	return io.Copy(struct{ io.Writer }{dst}, struct{ io.Reader }{src})
}

// Failing is a recorder whose body writes fail, as a write to a client that went away does: Write reports Err and
// takes nothing, ReadFrom takes the first byte of src and then reports Err. It notes every status it is given.
type Failing struct {
	*httptest.ResponseRecorder

	// Err is what Write and ReadFrom return.
	Err error
	// Statuses is every status given to WriteHeader, in order.
	Statuses *[]int
}

// WriteHeader notes the status and passes it on.
func (f Failing) WriteHeader(code int) {
	*f.Statuses = append(*f.Statuses, code)
	f.ResponseRecorder.WriteHeader(code)
}

// Write fails.
func (f Failing) Write([]byte) (int, error) { return 0, f.Err }

// ReadFrom copies one byte of src, then fails midway.
func (f Failing) ReadFrom(src io.Reader) (int64, error) {
	n, _ := io.CopyN(f.ResponseRecorder, src, 1)

	return n, f.Err
}
