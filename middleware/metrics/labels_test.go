package metrics_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/blackbirdworks/huma-middleware/middleware/metrics"
)

func TestRoutePattern(t *testing.T) {
	t.Parallel()

	const (
		nested = "/a/b"
		health = "health"
	)

	tests := []struct {
		name    string
		pattern string
		want    string
	}{
		{name: "no route matched", pattern: "/", want: nested},
		{name: "no pattern", pattern: "", want: nested},
		{name: "method only root", pattern: "GET /", want: nested},
		{name: "static route", pattern: "GET /" + health, want: "/" + health},
		{name: "no method", pattern: "/" + health, want: "/" + health},
		{name: "parameter", pattern: "POST /v1/records/{itemKey}/eval", want: "/v1/records/:itemKey/eval"},
		{name: "two parameters", pattern: "/a/{x}/b/{y}", want: "/a/:x/b/:y"},
		{name: "rest of the path", pattern: "GET /files/{path...}", want: "/files/*"},
		{name: "anchored path", pattern: "GET /debug/pprof/{$}", want: "/debug/pprof/"},
		{name: "host and path", pattern: "example.com/x/{id}", want: "example.com/x/:id"},
		{name: "tab after the method", pattern: "GET\t/items/{id}", want: "/items/:id"},
		{name: "several blanks after the method", pattern: "GET \t /items/{id}", want: "/items/:id"},
		{name: "unclosed brace", pattern: "GET /x/{id", want: "/x/{id"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, nested, http.NoBody)
			req.Pattern = tt.pattern

			assert.Equal(t, tt.want, metrics.RoutePattern(req))
		})
	}
}
