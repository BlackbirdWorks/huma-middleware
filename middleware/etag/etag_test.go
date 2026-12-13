package etag_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/danielgtaylor/huma/v2/humatest"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/etag"
)

const (
	tag     = `"12-abc"`
	tagA    = `"a"`
	tagB    = `"b"`
	tagV1   = `"v1"`
	docPath = "/doc"
	docBody = `{"name":"x"}` + "\n"
)

// document is the output of the operation the validator is tested with.
type document struct {
	Body struct {
		Name string `json:"name"`
	}
	Status int
}

// newAPI serves one operation, GET /doc, behind a huma API of the adapter, with the middleware.
func newAPI(
	adapter string, handler func(context.Context, *struct{}) (*document, error), mws ...etag.Middleware,
) http.Handler {
	cfg := huma.DefaultConfig("test", "1.0.0")
	cfg.OpenAPIPath, cfg.DocsPath, cfg.SchemasPath = "", "", ""
	cfg.CreateHooks = nil
	op := huma.Operation{OperationID: "doc", Method: http.MethodGet, Path: docPath, Middlewares: mws}

	if adapter == "chi" {
		router := chi.NewMux()
		huma.Register(humachi.New(router, cfg), op, handler)

		return router
	}

	mux := http.NewServeMux()
	huma.Register(humago.New(mux, cfg), op, handler)

	return mux
}

func TestBodyTag(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		body string
		want string
	}{
		{name: "empty", body: "", want: `"0-da39a3ee5e6b4b0d3255bfef95601890afd80709"`},
		{
			name: "a json document",
			body: `{"flags":{"test-flag":1012343640,"test-flag2":4000570807},"hash":2288668776}` + "\n",
			want: `"77-acddbd6524b942c89c572237829efa3fef4c15de"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, etag.BodyTag([]byte(tt.body)))
		})
	}
}

func TestMatches(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		ifNoneMatch string
		tag         string
		want        bool
	}{
		{name: "same strong tag", ifNoneMatch: tag, tag: tag, want: true},
		{name: "weak request tag", ifNoneMatch: "W/" + tag, tag: tag, want: true},
		{name: "weak response tag", ifNoneMatch: tag, tag: "W/" + tag, want: true},
		{name: "list, tag last", ifNoneMatch: `"a", ` + tag, tag: tag, want: true},
		{name: "list, no spaces", ifNoneMatch: `"a",` + tag + `,"b"`, tag: tag, want: true},
		{name: "list, weak tag among others", ifNoneMatch: `"a" , W/` + tag, tag: tag, want: true},
		{name: "star", ifNoneMatch: "*", tag: tag, want: true},
		{name: "star in a list", ifNoneMatch: `"a", *`, tag: tag, want: true},
		{name: "other tag", ifNoneMatch: `"other"`, tag: tag, want: false},
		{name: "list without the tag", ifNoneMatch: `"a", "b"`, tag: tag, want: false},
		{name: "tag without quotes", ifNoneMatch: "12-abc", tag: tag, want: false},
		{name: "empty header", ifNoneMatch: "", tag: tag, want: false},
		{name: "empty items", ifNoneMatch: ",,", tag: tag, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, etag.Matches(tt.ifNoneMatch, tt.tag))
		})
	}
}

func TestMatchesAny(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		lines []string
		want  bool
	}{
		{name: "one line, the tag", lines: []string{tag}, want: true},
		{name: "two lines, the tag on the second", lines: []string{tagA, tag}, want: true},
		{name: "two lines, a list on the second", lines: []string{tagA, `"b", ` + tag}, want: true},
		{name: "two lines, star on the first", lines: []string{"*", tagA}, want: true},
		{name: "two lines, no match", lines: []string{tagA, tagB}, want: false},
		{name: "no line", lines: nil, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, etag.MatchesAny(tt.lines, tag))
		})
	}
}

// TestValidator checks the middleware of an operation whose handler names the tag of its answer, under two adapters:
// the tag goes with a 200 and a 304 only, a 304 has no body, and the handler builds nothing for a request that holds
// the tag.
func TestValidator(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		tag         string
		wantBody    string
		wantETag    string
		ifNoneMatch []string
		status      int
		wantStatus  int
		wantBuilt   int
		failing     bool
	}{
		{name: "no condition", tag: tagV1, wantStatus: 200, wantBody: docBody, wantETag: tagV1, wantBuilt: 1},
		{name: "matching", tag: tagV1, ifNoneMatch: []string{tagV1}, wantStatus: 304, wantETag: tagV1},
		{name: "matching weak", tag: tagV1, ifNoneMatch: []string{"W/" + tagV1}, wantStatus: 304, wantETag: tagV1},
		{
			name:        "matching in a list",
			tag:         tagV1,
			ifNoneMatch: []string{`"a", ` + tagV1},
			wantStatus:  304,
			wantETag:    tagV1,
		},
		{
			name:        "matching on the second line",
			tag:         tagV1,
			ifNoneMatch: []string{tagA, tagV1},
			wantStatus:  304,
			wantETag:    tagV1,
		},
		{name: "star", tag: tagV1, ifNoneMatch: []string{"*"}, wantStatus: 304, wantETag: tagV1},
		{
			name: "another tag", tag: tagV1, ifNoneMatch: []string{`"v0"`}, wantStatus: 200, wantBody: docBody,
			wantETag: tagV1, wantBuilt: 1,
		},
		{name: "no tag named", ifNoneMatch: []string{tagV1}, wantStatus: 200, wantBody: docBody, wantBuilt: 1},
		{
			name: "an error answer carries no tag", tag: tagV1, failing: true, wantStatus: 418,
			wantBody: `{"title":"I'm a teapot","status":418,"detail":"tea"}` + "\n", wantBuilt: 1,
		},
		{
			name: "another status carries no tag", tag: tagV1, status: 202, wantStatus: 202, wantBody: docBody,
			wantBuilt: 1,
		},
	}

	t.Run("derived contexts", func(t *testing.T) {
		t.Parallel()
		runDerived(t)
	})

	for _, adapter := range []string{"go", "chi"} {
		for _, tt := range tests {
			t.Run(adapter+" "+tt.name, func(t *testing.T) {
				t.Parallel()

				built := 0
				handler := scriptedAPI(adapter, tt.tag, tt.status, tt.failing, &built)

				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, docPath, http.NoBody)
				for _, line := range tt.ifNoneMatch {
					req.Header.Add("If-None-Match", line)
				}

				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)

				assert.Equal(t, tt.wantStatus, rec.Code)
				assert.JSONEq(t, orEmpty(tt.wantBody), orEmpty(rec.Body.String()))
				assert.Equal(t, tt.wantETag, rec.Header().Get("ETag"))
				assert.Equal(t, tt.wantBuilt, built)
			})
		}
	}
}

// runDerived checks the contexts that a middleware in front of the handler derives: they keep the validator and the
// status, as the access log reads the status of the context it wraps.
func runDerived(t *testing.T) {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, docPath, http.NoBody)
	rec := httptest.NewRecorder()
	ctx := humatest.NewContext(&huma.Operation{OperationID: "x", Path: docPath}, req, rec)

	var seen, derivedSeen int

	etag.Validator()(ctx, func(inner huma.Context) {
		inner.SetStatus(http.StatusNotModified)
		seen = inner.Status()
		derivedSeen = huma.WithContext(inner, inner.Context()).Status()
	})

	assert.Equal(t, http.StatusNotModified, seen)
	assert.Equal(t, http.StatusNotModified, derivedSeen)
}

// scriptedAPI serves a handler that names the tag, answers 304 when the request holds it, and else builds its answer
// (counted in built): the answer of the status, or an error when failing.
func scriptedAPI(adapter, tag string, status int, failing bool, built *int) http.Handler {
	return newAPI(adapter, func(ctx context.Context, _ *struct{}) (*document, error) {
		// a handler that fails after it named the tag: the error answer must not carry it
		if etag.Revalidate(ctx, tag) && !failing {
			return &document{Status: http.StatusNotModified}, nil
		}

		*built++

		if failing {
			return nil, huma.Error418Teapot("tea")
		}

		out := &document{Status: http.StatusOK}
		if status != 0 {
			out.Status = status
		}

		out.Body.Name = "x"

		return out, nil
	}, etag.Validator())
}

// orEmpty makes an empty body a JSON value, for a comparison that is by structure.
func orEmpty(body string) string {
	if body == "" {
		return "null"
	}

	return body
}

// TestServe checks the middleware that is given the context of the request: the handler sees the value of that
// context, and the validator in it.
func TestServe(t *testing.T) {
	t.Parallel()

	type ctxKey struct{}

	tests := []struct {
		name        string
		ifNoneMatch string
		wantSeen    string
		wantStatus  int
	}{
		{name: "tag not held", wantStatus: 200, wantSeen: "value"},
		{name: "tag held", ifNoneMatch: tagV1, wantStatus: 304, wantSeen: "value"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			seen := ""
			auth := func(ctx huma.Context, next func(huma.Context)) {
				etag.Serve(context.WithValue(ctx.Context(), ctxKey{}, "value"), ctx, next)
			}
			handler := newAPI("go", func(ctx context.Context, _ *struct{}) (*document, error) {
				seen, _ = ctx.Value(ctxKey{}).(string)

				if etag.Revalidate(ctx, tagV1) {
					return &document{Status: http.StatusNotModified}, nil
				}

				return &document{Status: http.StatusOK}, nil
			}, auth)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, docPath, http.NoBody)
			if tt.ifNoneMatch != "" {
				req.Header.Set("If-None-Match", tt.ifNoneMatch)
			}

			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			assert.Equal(t, tt.wantStatus, rec.Code)
			assert.Equal(t, tt.wantSeen, seen)
			assert.Equal(t, tagV1, rec.Header().Get("ETag"))
		})
	}
}

// TestRevalidate checks the answer of a handler that runs without the middleware: it names nothing and never matches.
func TestRevalidate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		tag  string
		want bool
	}{
		{name: "a tag", tag: tagV1, want: false},
		{name: "no tag", tag: "", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.False(t, etag.Revalidate(t.Context(), tt.tag))
			require.Equal(t, tt.want, etag.Revalidate(t.Context(), tt.tag))
		})
	}
}
