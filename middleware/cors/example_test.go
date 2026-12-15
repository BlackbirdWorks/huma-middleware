package cors_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"

	"github.com/blackbirdworks/huma-middleware/middleware/cors"
)

func ExampleHandler() {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /hello", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("hello")) })

	// Nothing is granted by default: every origin that may read the answers is named.
	mw, err := cors.Handler(
		cors.WithOrigins("https://app.example.com"),
		cors.WithHeaders("Content-Type"),
	)
	if err != nil {
		panic(err)
	}

	// Around the router, so that it answers the preflight request of every route.
	h := mw(mux)

	pre := httptest.NewRequestWithContext(context.Background(), http.MethodOptions, "/hello", http.NoBody)
	pre.Header.Set("Origin", "https://app.example.com")
	pre.Header.Set("Access-Control-Request-Method", "GET")
	pre.Header.Set("Access-Control-Request-Headers", "content-type")

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, pre)
	fmt.Println(
		rec.Code,
		rec.Header().Get("Access-Control-Allow-Origin"),
		rec.Header().Get("Access-Control-Allow-Headers"),
	)

	get := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/hello", http.NoBody)
	get.Header.Set("Origin", "https://evil.example")

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, get)
	fmt.Println(rec.Code, rec.Header().Get("Access-Control-Allow-Origin") == "", rec.Header().Get("Vary"))
	// Output:
	// 204 https://app.example.com content-type
	// 200 true Origin
}

func ExampleNew() {
	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("example", "1.0.0"))

	// A public API with no credentials may say that every origin can read it.
	mw, err := cors.New(cors.WithAnyOrigin())
	if err != nil {
		panic(err)
	}

	api.UseMiddleware(mw)
	huma.Get(api, "/hello", func(context.Context, *struct{}) (*struct{}, error) { return &struct{}{}, nil })

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/hello", http.NoBody)
	req.Header.Set("Origin", "https://any.example")

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	fmt.Println(rec.Code, rec.Header().Get("Access-Control-Allow-Origin"))
	// Output: 204 *
}
