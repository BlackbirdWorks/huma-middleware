package respwriter_test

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

	"github.com/blackbirdworks/huma-middleware/internal/respwriter"
)

type hijackRecorder struct{ *httptest.ResponseRecorder }

// readFromRecorder has ReadFrom like the writer of net/http.
type readFromRecorder struct{ *httptest.ResponseRecorder }

func (r readFromRecorder) ReadFrom(src io.Reader) (int64, error) {
	return io.Copy(struct{ io.Writer }{r.ResponseRecorder}, src)
}

// bothRecorder can be hijacked and has ReadFrom.
type bothRecorder struct{ readFromRecorder }

func (bothRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return nil, nil, http.ErrNotSupported
}

func (hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return nil, nil, http.ErrNotSupported
}

func TestSlot_Wrap(t *testing.T) {
	t.Parallel()

	tests := []struct {
		rw             http.ResponseWriter
		name           string
		wantHijacker   bool
		wantReaderFrom bool
	}{
		{name: "plain writer", rw: httptest.NewRecorder()},
		{name: "hijacker", rw: hijackRecorder{httptest.NewRecorder()}, wantHijacker: true},
		{name: "reader from", rw: readFromRecorder{httptest.NewRecorder()}, wantReaderFrom: true},
		{
			name: "both", rw: bothRecorder{readFromRecorder{httptest.NewRecorder()}},
			wantHijacker: true, wantReaderFrom: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var s respwriter.Slot
			w := s.Wrap(tt.rw)
			_, ok := w.(http.Hijacker)
			assert.Equal(t, tt.wantHijacker, ok)
			_, ok = w.(io.ReaderFrom)
			assert.Equal(t, tt.wantReaderFrom, ok)
			require.NoError(t, http.NewResponseController(w).Flush())
			assert.Equal(t, http.StatusOK, s.Status())
		})
	}
}

func TestSlot_Status(t *testing.T) {
	t.Parallel()

	tests := []struct {
		use  func(http.ResponseWriter)
		name string
		want int
	}{
		{name: "nothing sent", use: func(http.ResponseWriter) {}, want: 0},
		{
			name: "final status",
			use:  func(w http.ResponseWriter) { w.WriteHeader(http.StatusTeapot) },
			want: http.StatusTeapot,
		},
		{name: "early hints skipped", use: func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusEarlyHints)
			w.WriteHeader(http.StatusAccepted)
		}, want: http.StatusAccepted},
		{name: "read from implies ok", use: func(w http.ResponseWriter) { copyTo(w, "x") }, want: http.StatusOK},
		{name: "read from keeps the status", use: func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusPartialContent)
			copyTo(w, "x")
		}, want: http.StatusPartialContent},
		{
			name: "string implies ok",
			use:  func(w http.ResponseWriter) { _, _ = io.WriteString(w, "x") },
			want: http.StatusOK,
		},
		{
			name: "body implies ok",
			use:  func(w http.ResponseWriter) { _, _ = w.Write([]byte("x")) },
			want: http.StatusOK,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var s respwriter.Slot
			tt.use(s.Wrap(readFromRecorder{httptest.NewRecorder()}))
			assert.Equal(t, tt.want, s.Status())
		})
	}
}

// copyTo copies s to w with no WriterTo on the source, so that a ReadFrom of w is used.
func copyTo(w http.ResponseWriter, s string) {
	_, _ = io.Copy(w, struct{ io.Reader }{strings.NewReader(s)})
}

// tail is a body piece the size rows use.
const tail = "cde"

func TestSlot_Size(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		writes  []string
		strings []string
		copies  []string
		want    int64
	}{
		{name: "none", want: 0},
		{name: "two writes", writes: []string{"ab", tail}, want: 5},
		{name: "write and read from", writes: []string{"ab"}, copies: []string{tail}, want: 5},
		{name: "read from", copies: []string{tail, "f"}, want: 4},
		{name: "strings", strings: []string{"ab", tail}, want: 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var s respwriter.Slot
			w := s.Wrap(readFromRecorder{httptest.NewRecorder()})
			for _, p := range tt.writes {
				_, err := w.Write([]byte(p))
				require.NoError(t, err)
			}
			for _, p := range tt.strings {
				_, err := io.WriteString(w, p)
				require.NoError(t, err)
			}
			for _, p := range tt.copies {
				copyTo(w, p)
			}
			assert.Equal(t, tt.want, s.Size())
		})
	}
}
