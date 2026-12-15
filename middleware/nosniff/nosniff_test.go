package nosniff_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/humatest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/nosniff"
	"github.com/blackbirdworks/huma-middleware/middleware/recovery"
	"github.com/blackbirdworks/huma-middleware/testhelpers/writers"
)

const (
	value = "nosniff"
	field = "X-Content-Type-Options"
)

// row is the same handler in both forms (the huma one gets the context of the middleware) and the lines of the header
// that the response ends with.
type row struct {
	plain  func(w http.ResponseWriter)
	huma   func(c huma.Context)
	name   string
	method string
	want   []string
	status int
}

func rows() []row {
	nosn := []string{value}

	return []row{
		{
			name: "no write", status: 200, want: nosn,
			plain: func(http.ResponseWriter) {}, huma: func(huma.Context) {},
		},
		{
			name: "body without status", status: 200, want: nosn,
			plain: func(w http.ResponseWriter) { _, _ = w.Write([]byte("x")) },
			huma:  func(c huma.Context) { _, _ = c.BodyWriter().Write([]byte("x")) },
		},
		{
			name: "status then body", status: 201, want: nosn,
			plain: func(w http.ResponseWriter) { w.WriteHeader(http.StatusCreated); _, _ = w.Write([]byte("x")) },
			huma: func(c huma.Context) {
				c.SetStatus(http.StatusCreated)
				_, _ = c.BodyWriter().Write([]byte("x"))
			},
		},
		{
			name: "error status", status: 500, want: nosn,
			plain: func(w http.ResponseWriter) { w.WriteHeader(http.StatusInternalServerError) },
			huma:  func(c huma.Context) { c.SetStatus(http.StatusInternalServerError) },
		},
		{
			name: "not modified", status: 304, want: nosn,
			plain: func(w http.ResponseWriter) { w.WriteHeader(http.StatusNotModified) },
			huma:  func(c huma.Context) { c.SetStatus(http.StatusNotModified) },
		},
		{
			name: "head", method: http.MethodHead, status: 200, want: nosn,
			plain: func(w http.ResponseWriter) { w.WriteHeader(http.StatusOK) },
			huma:  func(c huma.Context) { c.SetStatus(http.StatusOK) },
		},
		{
			name: "flush first", status: 200, want: nosn,
			plain: func(w http.ResponseWriter) { _ = http.NewResponseController(w).Flush() },
			huma: func(c huma.Context) {
				f, ok := c.BodyWriter().(http.Flusher)
				if ok {
					f.Flush()
				}
			},
		},
		{
			name: "handler sets it too", status: 200, want: nosn,
			plain: func(w http.ResponseWriter) { w.Header().Set(field, value) },
			huma:  func(c huma.Context) { c.SetHeader(field, value) },
		},
		{
			name: "handler adds it again", status: 200, want: nosn,
			plain: func(w http.ResponseWriter) { w.Header().Add(field, value) },
			huma:  func(c huma.Context) { c.AppendHeader(field, value) },
		},
		{
			name: "handler turns it off", status: 200, want: nosn,
			plain: func(w http.ResponseWriter) { w.Header().Set(field, "sniff"); w.WriteHeader(http.StatusOK) },
			huma:  func(c huma.Context) { c.SetHeader(field, "sniff"); c.SetStatus(http.StatusOK) },
		},
		{
			name: "handler deletes it", status: 200, want: nosn,
			plain: func(w http.ResponseWriter) { w.Header().Del(field); _, _ = w.Write([]byte("x")) },
			huma:  func(c huma.Context) { c.SetHeader(field, ""); _, _ = c.BodyWriter().Write([]byte("x")) },
		},
		{
			name: "lower case name", status: 200, want: nosn,
			plain: func(w http.ResponseWriter) { w.Header()["x-content-type-options"] = []string{"sniff"} },
			huma:  func(c huma.Context) { c.SetHeader("x-content-type-options", "sniff") },
		},
	}
}

func request(method string) *http.Request {
	if method == "" {
		method = http.MethodGet
	}

	return httptest.NewRequestWithContext(context.Background(), method, "/", http.NoBody)
}

func TestHandler(t *testing.T) {
	t.Parallel()

	for _, tt := range rows() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			rec := httptest.NewRecorder()
			nosniff.Handler()(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { tt.plain(w) })).
				ServeHTTP(rec, request(tt.method))

			assert.Equal(t, tt.status, rec.Code)
			assert.Equal(t, tt.want, rec.Result().Header.Values(field))
		})
	}

	// the panic of a handler, recovered inside the middleware and outside it
	guards := []struct {
		build func(h http.Handler) http.Handler
		name  string
	}{
		{
			name:  "recovery inside",
			build: func(h http.Handler) http.Handler { return nosniff.Handler()(recovery.Handler()(h)) },
		},
		{
			name:  "recovery outside",
			build: func(h http.Handler) http.Handler { return recovery.Handler()(nosniff.Handler()(h)) },
		},
	}
	for _, tt := range guards {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			rec := httptest.NewRecorder()
			tt.build(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") })).
				ServeHTTP(rec, request(""))

			assert.Equal(t, http.StatusInternalServerError, rec.Code)
			assert.Equal(t, []string{value}, rec.Result().Header.Values(field))
		})
	}

	t.Run("capabilities", func(t *testing.T) {
		t.Parallel()

		var calls int

		both := writers.Both{Hijacker: &writers.Hijacker{ResponseRecorder: httptest.NewRecorder()}, Calls: &calls}
		nosniff.Handler()(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			h, ok := w.(http.Hijacker)
			assert.True(t, ok, "hijacker kept")

			rf, ok := w.(io.ReaderFrom)
			assert.True(t, ok, "ReaderFrom kept")

			_, err := rf.ReadFrom(strings.NewReader("abc"))
			assert.NoError(t, err)

			_, _, err = h.Hijack()
			assert.NoError(t, err)
		})).ServeHTTP(both, request(""))

		assert.Equal(t, 1, calls)
		assert.Equal(t, []string{value}, both.Header().Values(field))
	})
}

func TestNew(t *testing.T) {
	t.Parallel()

	for _, tt := range rows() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			rec := httptest.NewRecorder()
			ctx := humatest.NewContext(&huma.Operation{OperationID: "x", Path: "/"}, request(tt.method), rec)

			nosniff.New()(ctx, tt.huma)

			assert.Equal(t, tt.status, rec.Code)
			assert.Equal(t, tt.want, rec.Result().Header.Values(field))
		})
	}

	t.Run("derived context keeps it", func(t *testing.T) {
		t.Parallel()

		rec := httptest.NewRecorder()
		ctx := humatest.NewContext(&huma.Operation{OperationID: "x", Path: "/"}, request(""), rec)

		nosniff.New()(ctx, func(c huma.Context) {
			d := huma.WithContext(c, context.Background())
			d.SetHeader(field, "sniff")
			d.SetStatus(http.StatusOK)
		})

		assert.Equal(t, []string{value}, rec.Result().Header.Values(field))
	})

	t.Run("flush without a flusher", func(t *testing.T) {
		t.Parallel()

		rec := httptest.NewRecorder()
		ctx := humatest.NewContext(&huma.Operation{OperationID: "x", Path: "/"}, request(""), rec)

		nosniff.New()(ctx, func(c huma.Context) {
			type flusher interface{ FlushError() error }

			f, ok := c.BodyWriter().(flusher)
			require.True(t, ok)
			assert.NoError(t, f.FlushError())
		})

		assert.Equal(t, []string{value}, rec.Result().Header.Values(field))
	})
}
