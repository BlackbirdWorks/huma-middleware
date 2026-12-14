package respwriter_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/internal/respwriter"
	"github.com/blackbirdworks/huma-middleware/testhelpers/writers"
)

func TestSlot_Wrap(t *testing.T) {
	t.Parallel()

	tests := []struct {
		rw             http.ResponseWriter
		name           string
		wantHijacker   bool
		wantReaderFrom bool
	}{
		{name: "plain writer", rw: httptest.NewRecorder()},
		{
			name:         "hijacker",
			rw:           &writers.Hijacker{ResponseRecorder: httptest.NewRecorder(), Err: http.ErrNotSupported},
			wantHijacker: true,
		},
		{name: "reader from", rw: writers.ReaderFrom{ResponseRecorder: httptest.NewRecorder()}, wantReaderFrom: true},
		{
			name: "both",
			rw: writers.Both{
				Hijacker: &writers.Hijacker{ResponseRecorder: httptest.NewRecorder(), Err: http.ErrNotSupported},
			},
			wantHijacker:   true,
			wantReaderFrom: true,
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
		{name: "status past 999 refused", use: refused(1000), want: 0},
		{name: "status zero refused", use: refused(0), want: 0},
		{name: "negative status refused", use: refused(-200), want: 0},
		{name: "status refused then a real one", use: func(w http.ResponseWriter) {
			refused(99)(w)
			w.WriteHeader(http.StatusAccepted)
		}, want: http.StatusAccepted},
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
			tt.use(s.Wrap(writers.ReaderFrom{ResponseRecorder: httptest.NewRecorder()}))
			assert.Equal(t, tt.want, s.Status())
		})
	}
}

// refused writes a status that net/http panics for, and recovers from the panic.
func refused(code int) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		defer func() { _ = recover() }()

		w.WriteHeader(code)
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
			var calls int
			w := s.Wrap(writers.ReaderFrom{ResponseRecorder: httptest.NewRecorder(), Calls: &calls})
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
			assert.Equal(t, len(tt.copies), calls, "every copy goes through the ReadFrom of the writer")
		})
	}
}
