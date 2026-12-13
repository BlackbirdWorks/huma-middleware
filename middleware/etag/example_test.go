package etag_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"

	"github.com/blackbirdworks/huma-middleware/middleware/etag"
)

// ExampleBodyTag answers a plain handler with a tag and a 304 for a client that holds it.
func ExampleBodyTag() {
	body := []byte("hello\n")
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tag := etag.BodyTag(body)
		w.Header().Set("ETag", tag)

		if etag.MatchesAny(r.Header.Values("If-None-Match"), tag) {
			w.WriteHeader(http.StatusNotModified)

			return
		}

		_, _ = w.Write(body)
	})

	first := httptest.NewRecorder()
	handler.ServeHTTP(first, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", http.NoBody))
	fmt.Println(first.Code, first.Header().Get("ETag"))

	again := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", http.NoBody)
	again.Header.Set("If-None-Match", first.Header().Get("ETag"))

	second := httptest.NewRecorder()
	handler.ServeHTTP(second, again)
	fmt.Println(second.Code, second.Body.Len())
	// Output:
	// 200 "6-f572d396fae9206628714fb2ce00f72e94f2258f"
	// 304 0
}

// ExampleMatches compares an If-None-Match value with a tag: weak comparison, lists and star.
func ExampleMatches() {
	fmt.Println(etag.Matches(`"a", W/"b"`, `"b"`), etag.Matches("*", `"b"`), etag.Matches(`"a"`, `"b"`))
	// Output: true true false
}

// ExampleValidator lets the handler of a huma operation answer 304 before it builds the answer.
func ExampleValidator() {
	// document is the output of the operation: the status the handler chooses and the body it builds.
	type document struct {
		Body struct {
			Name string `json:"name"`
		}
		Status int
	}

	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("example", "1.0.0"))

	// the validator lets GET and HEAD take a 304; etag.WithMethods names others (see the package documentation)
	validator, err := etag.Validator()
	if err != nil {
		panic(err)
	}

	huma.Register(api, huma.Operation{
		OperationID: "get-doc", Method: http.MethodGet, Path: "/doc",
		Middlewares: huma.Middlewares{validator},
	}, func(ctx context.Context, _ *struct{}) (*document, error) {
		if etag.Revalidate(ctx, `"v1"`) {
			return &document{Status: http.StatusNotModified}, nil
		}

		out := &document{Status: http.StatusOK}
		out.Body.Name = "built"

		return out, nil
	})

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/doc", http.NoBody)
	req.Header.Set("If-None-Match", `"v1"`)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	fmt.Println(rec.Code, rec.Header().Get("ETag"))
	// Output: 304 "v1"
}
