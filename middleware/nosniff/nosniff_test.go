package nosniff_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/humatest"
	"github.com/stretchr/testify/assert"

	"github.com/blackbirdworks/huma-middleware/middleware/nosniff"
)

const value = "nosniff"

// row is a handler behind the middleware and the X-Content-Type-Options lines the response ends with.
type row struct {
	handler func(w http.ResponseWriter)
	name    string
	want    []string
	status  int
}

func rows() []row {
	nosn := []string{value}

	return []row{
		{name: "ok", handler: func(w http.ResponseWriter) { _, _ = w.Write([]byte("x")) }, status: 200, want: nosn},
		{
			name:    "error status",
			handler: func(w http.ResponseWriter) { w.WriteHeader(http.StatusInternalServerError) },
			status:  500,
			want:    nosn,
		},
		{
			name:    "not modified",
			handler: func(w http.ResponseWriter) { w.WriteHeader(http.StatusNotModified) },
			status:  304,
			want:    nosn,
		},
		{
			name: "headers written early", status: 200, want: nosn,
			handler: func(w http.ResponseWriter) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("x"))
			},
		},
		{
			name: "handler sets it too", status: 200, want: nosn,
			handler: func(w http.ResponseWriter) { w.Header().Set("X-Content-Type-Options", value) },
		},
		{
			name: "handler adds it again", status: 200, want: []string{nosn[0], nosn[0]},
			handler: func(w http.ResponseWriter) { w.Header().Add("X-Content-Type-Options", value) },
		},
	}
}

func TestHandler(t *testing.T) {
	t.Parallel()

	for _, tt := range rows() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			rec := httptest.NewRecorder()
			nosniff.Handler()(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { tt.handler(w) })).
				ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", http.NoBody))

			assert.Equal(t, tt.status, rec.Code)
			assert.Equal(t, tt.want, rec.Header().Values("X-Content-Type-Options"))
		})
	}
}

func TestNew(t *testing.T) {
	t.Parallel()

	for _, tt := range rows() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			rec := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", http.NoBody)
			ctx := humatest.NewContext(&huma.Operation{OperationID: "x", Path: "/"}, req, rec)

			nosniff.New()(ctx, func(huma.Context) { tt.handler(rec) })

			assert.Equal(t, tt.status, rec.Code)
			assert.Equal(t, tt.want, rec.Header().Values("X-Content-Type-Options"))
		})
	}
}
