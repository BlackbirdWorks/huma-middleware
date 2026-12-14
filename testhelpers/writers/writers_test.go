package writers_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/testhelpers/writers"
)

// errWriteTo is what a source with a WriteTo returns when it is asked to write itself.
var errWriteTo = errors.New("write to used")

// writeToSource has a Read and a WriteTo that fails: a copy that uses the WriteTo fails and copies nothing.
type writeToSource struct {
	io.Reader
}

func (writeToSource) WriteTo(io.Writer) (int64, error) { return 0, errWriteTo }

func TestHijacker_Hijack(t *testing.T) {
	t.Parallel()

	tests := []struct {
		err     error
		wantErr error
		name    string
	}{
		{name: "no error"},
		{name: "error given", err: http.ErrNotSupported, wantErr: http.ErrNotSupported},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			h := &writers.Hijacker{ResponseRecorder: httptest.NewRecorder(), Err: tt.err}
			conn, rw, err := h.Hijack()
			assert.Nil(t, conn)
			assert.Nil(t, rw)
			assert.Equal(t, tt.wantErr, err)
			assert.True(t, h.Hijacked)
		})
	}
}

func TestReaderFrom_ReadFrom(t *testing.T) {
	t.Parallel()

	tests := []struct {
		src       io.Reader
		name      string
		wantBody  string
		wantCalls int
	}{
		{name: "plain reader", src: struct{ io.Reader }{strings.NewReader("abc")}, wantBody: "abc", wantCalls: 1},
		{name: "source with write to", src: writeToSource{strings.NewReader("read")}, wantBody: "read", wantCalls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var calls int
			rec := httptest.NewRecorder()
			n, err := writers.ReaderFrom{ResponseRecorder: rec, Calls: &calls}.ReadFrom(tt.src)
			require.NoError(t, err)
			assert.Equal(t, int64(len(tt.wantBody)), n)
			assert.Equal(t, tt.wantBody, rec.Body.String())
			assert.Equal(t, tt.wantCalls, calls)
		})
	}
}

func TestBoth_ReadFrom(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		src      io.Reader
		wantBody string
	}{
		{name: "plain reader", src: strings.NewReader("abc"), wantBody: "abc"},
		{name: "source with write to", src: writeToSource{strings.NewReader("read")}, wantBody: "read"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var calls int
			rec := httptest.NewRecorder()
			b := writers.Both{Hijacker: &writers.Hijacker{ResponseRecorder: rec}, Calls: &calls}
			n, err := b.ReadFrom(tt.src)
			require.NoError(t, err)
			assert.Equal(t, int64(len(tt.wantBody)), n)
			assert.Equal(t, tt.wantBody, rec.Body.String())
			assert.Equal(t, 1, calls)
		})
	}
}

var errGone = errors.New("client gone")

func TestFailing_WriteHeader(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		codes []int
	}{
		{name: "none"},
		{name: "one", codes: []int{http.StatusTeapot}},
		{name: "two in order", codes: []int{http.StatusContinue, http.StatusOK}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var got []int
			f := writers.Failing{ResponseRecorder: httptest.NewRecorder(), Err: errGone, Statuses: &got}
			for _, c := range tt.codes {
				f.WriteHeader(c)
			}
			assert.Equal(t, tt.codes, got)
		})
	}
}

func TestFailing_Write(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		body string
	}{
		{name: "empty"},
		{name: "bytes", body: "hello"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec := httptest.NewRecorder()
			f := writers.Failing{ResponseRecorder: rec, Err: errGone, Statuses: new([]int)}
			n, err := f.Write([]byte(tt.body))
			require.ErrorIs(t, err, errGone)
			assert.Zero(t, n)
			assert.Empty(t, rec.Body.String())
		})
	}
}

func TestFailing_ReadFrom(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		src   string
		want  string
		wantN int64
	}{
		{name: "empty source", wantN: 0, want: ""},
		{name: "one byte then the failure", src: "hello", wantN: 1, want: "h"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec := httptest.NewRecorder()
			f := writers.Failing{ResponseRecorder: rec, Err: errGone, Statuses: new([]int)}
			n, err := f.ReadFrom(strings.NewReader(tt.src))
			require.ErrorIs(t, err, errGone)
			assert.Equal(t, tt.wantN, n)
			assert.Equal(t, tt.want, rec.Body.String())
		})
	}
}
