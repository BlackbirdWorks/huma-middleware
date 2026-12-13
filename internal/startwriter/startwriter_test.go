package startwriter_test

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/internal/startwriter"
)

// hijackRecorder is a response writer that can be hijacked.
type hijackRecorder struct {
	*httptest.ResponseRecorder
}

func (hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) { return nil, nil, nil }

// readerFromRecorder is a response writer that has ReadFrom, like the one of net/http.
type readerFromRecorder struct {
	*httptest.ResponseRecorder
}

func (r readerFromRecorder) ReadFrom(src io.Reader) (int64, error) {
	return io.Copy(r.ResponseRecorder, struct{ io.Reader }{src}) //nolint:wrapcheck // test double
}

// bothRecorder can be hijacked and has ReadFrom.
type bothRecorder struct {
	hijackRecorder
}

func (r bothRecorder) ReadFrom(src io.Reader) (int64, error) {
	return io.Copy(r.ResponseRecorder, struct{ io.Reader }{src}) //nolint:wrapcheck // test double
}

// TestInterim checks which statuses start the final response.
func TestInterim(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		code int
		want bool
	}{
		{name: "continue", code: http.StatusContinue, want: true},
		{name: nameEarlyHints, code: http.StatusEarlyHints, want: true},
		{name: "switching protocols", code: http.StatusSwitchingProtocols},
		{name: "ok", code: http.StatusOK},
		{name: "server error", code: http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, startwriter.Interim(tt.code))
		})
	}
}

// TestWrap checks when the response counts as started and that the capabilities of the writer stay reachable.
func TestWrap(t *testing.T) {
	t.Parallel()

	tests := []struct {
		use         func(w http.ResponseWriter)
		name        string
		wantStarted bool
	}{
		{name: "nothing", use: func(http.ResponseWriter) {}},
		{name: nameEarlyHints, use: func(w http.ResponseWriter) { w.WriteHeader(http.StatusEarlyHints) }},
		{name: "status", use: func(w http.ResponseWriter) { w.WriteHeader(http.StatusAccepted) }, wantStarted: true},
		{name: "body", use: func(w http.ResponseWriter) { _, _ = w.Write([]byte("x")) }, wantStarted: true},
		{name: "flush", use: func(w http.ResponseWriter) { f, _ := w.(http.Flusher); f.Flush() }, wantStarted: true},
		{
			name:        "controller flush",
			use:         func(w http.ResponseWriter) { require.NoError(t, http.NewResponseController(w).Flush()) },
			wantStarted: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec := httptest.NewRecorder()
			w, started := startwriter.Wrap(rec)
			_, isHijacker := w.(http.Hijacker)
			assert.False(t, isHijacker, "not a hijacker when the writer is not")
			assert.False(t, started())
			tt.use(w)
			assert.Equal(t, tt.wantStarted, started())
		})
	}

	t.Run("hijack", func(t *testing.T) {
		t.Parallel()
		w, started := startwriter.Wrap(hijackRecorder{httptest.NewRecorder()})
		h, ok := w.(http.Hijacker)
		require.True(t, ok, "a hijacker when the writer is")
		assert.False(t, started())
		_, _, err := h.Hijack()
		require.NoError(t, err)
		assert.True(t, started())
	})

	t.Run("read from", func(t *testing.T) {
		t.Parallel()
		w, started := startwriter.Wrap(readerFromRecorder{httptest.NewRecorder()})
		_, isHijacker := w.(http.Hijacker)
		assert.False(t, isHijacker)
		rf, ok := w.(io.ReaderFrom)
		require.True(t, ok, "a ReaderFrom when the writer is")
		assert.False(t, started())
		n, err := rf.ReadFrom(strings.NewReader("abc"))
		require.NoError(t, err)
		assert.Equal(t, int64(3), n)
		assert.True(t, started())
	})

	t.Run("hijack and read from", func(t *testing.T) {
		t.Parallel()
		w, started := startwriter.Wrap(bothRecorder{hijackRecorder{httptest.NewRecorder()}})
		h, isHijacker := w.(http.Hijacker)
		require.True(t, isHijacker)
		rf, isReaderFrom := w.(io.ReaderFrom)
		require.True(t, isReaderFrom)
		_, err := rf.ReadFrom(strings.NewReader("abc"))
		require.NoError(t, err)
		assert.True(t, started())
		_, _, err = h.Hijack()
		require.NoError(t, err)
	})

	t.Run("no read from", func(t *testing.T) {
		t.Parallel()
		w, _ := startwriter.Wrap(httptest.NewRecorder())
		_, ok := w.(io.ReaderFrom)
		assert.False(t, ok, "not a ReaderFrom when the writer is not")
	})
}

func TestSlot_Wrap(t *testing.T) {
	t.Parallel()

	tests := []struct {
		rw           http.ResponseWriter
		name         string
		wantHijacker bool
	}{
		{name: "plain writer", rw: httptest.NewRecorder()},
		{name: "hijacker", rw: hijackRecorder{httptest.NewRecorder()}, wantHijacker: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var s startwriter.Slot
			w := s.Wrap(tt.rw)
			_, ok := w.(http.Hijacker)
			assert.Equal(t, tt.wantHijacker, ok)
			assert.False(t, s.Started())
			_, err := w.Write([]byte("x"))
			require.NoError(t, err)
			assert.True(t, s.Started())
		})
	}
}

func TestSlot_Started(t *testing.T) {
	t.Parallel()

	tests := []struct {
		use  func(http.ResponseWriter)
		name string
		want bool
	}{
		{name: "nothing", use: func(http.ResponseWriter) {}},
		{name: nameEarlyHints, use: func(w http.ResponseWriter) { w.WriteHeader(http.StatusEarlyHints) }},
		{name: "final status", use: func(w http.ResponseWriter) { w.WriteHeader(http.StatusOK) }, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var s startwriter.Slot
			tt.use(s.Wrap(httptest.NewRecorder()))
			assert.Equal(t, tt.want, s.Started())
		})
	}
}

const nameEarlyHints = "early hints"

// connRecorder is a response writer whose hijack gives a fixed connection, or fails.
type connRecorder struct {
	*httptest.ResponseRecorder

	conn net.Conn
	err  error
}

func (r connRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) { return r.conn, nil, r.err }

func TestSlot_Hijacked(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		hijack  bool
		fail    bool
		wantNil bool
	}{
		{name: "not hijacked", wantNil: true},
		{name: "hijacked", hijack: true},
		{name: "hijack failed", hijack: true, fail: true, wantNil: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			conn, other := net.Pipe()
			t.Cleanup(func() { assert.NoError(t, other.Close()) })
			rec := connRecorder{ResponseRecorder: httptest.NewRecorder(), conn: conn}
			if tt.fail {
				rec.err = http.ErrNotSupported
			}
			var s startwriter.Slot
			w := s.Wrap(rec)
			if tt.hijack {
				h, ok := w.(http.Hijacker)
				require.True(t, ok)
				_, _, err := h.Hijack()
				assert.Equal(t, tt.fail, err != nil)
			}
			if tt.wantNil {
				assert.Nil(t, s.Hijacked())

				return
			}
			assert.Same(t, conn, s.Hijacked())
		})
	}
}
