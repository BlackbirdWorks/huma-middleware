package respwriter_test

import (
	"bufio"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/internal/respwriter"
)

type hijackRecorder struct{ *httptest.ResponseRecorder }

func (hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return nil, nil, http.ErrNotSupported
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

			var s respwriter.Slot
			w := s.Wrap(tt.rw)
			_, ok := w.(http.Hijacker)
			assert.Equal(t, tt.wantHijacker, ok)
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
			tt.use(s.Wrap(httptest.NewRecorder()))
			assert.Equal(t, tt.want, s.Status())
		})
	}
}

func TestSlot_Size(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		writes []string
		want   int64
	}{
		{name: "none", want: 0},
		{name: "two writes", writes: []string{"ab", "cde"}, want: 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var s respwriter.Slot
			w := s.Wrap(httptest.NewRecorder())
			for _, p := range tt.writes {
				_, err := w.Write([]byte(p))
				require.NoError(t, err)
			}
			assert.Equal(t, tt.want, s.Size())
		})
	}
}
