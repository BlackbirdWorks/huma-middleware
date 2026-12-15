package nosniff_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"

	"github.com/blackbirdworks/huma-middleware/middleware/nosniff"
)

func ExampleNew() {
	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("example", "1.0.0"))
	api.UseMiddleware(nosniff.New())
	huma.Get(api, "/hello", func(context.Context, *struct{}) (*struct{}, error) { return &struct{}{}, nil })

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/hello", http.NoBody))
	fmt.Println(rec.Code, rec.Header().Get("X-Content-Type-Options"))
	// Output: 204 nosniff
}

func ExampleHandler() {
	// around the router, so that the 404 and the 405 of the router carry the header too
	h := nosniff.Handler()(http.NotFoundHandler())

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", http.NoBody))
	fmt.Println(rec.Code, rec.Header().Get("X-Content-Type-Options"))
	// Output: 404 nosniff
}
