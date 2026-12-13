package etag_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/etag"
)

// refOpaque is the reference of the weak comparison of RFC 9110 section 13.1.2, written apart from the code: an item
// loses its white space and one "W/" prefix.
func refOpaque(item string) string {
	item = strings.TrimFunc(item, unicode.IsSpace)

	return strings.TrimPrefix(item, "W/")
}

// refMatches is the reference of [etag.Matches]: any item of the comma separated list is "*" or has the opaque tag of
// the entity tag.
func refMatches(header, tag string) bool {
	want := strings.TrimPrefix(tag, "W/")

	for item := range strings.SplitSeq(header, ",") {
		if got := refOpaque(item); got == "*" || got == want {
			return true
		}
	}

	return false
}

// FuzzMatches checks the weak comparison against the reference, and its properties: star matches any tag, the weak
// prefix of the tag changes nothing, a tag never matches a header that holds only another tag, and the lines of
// [etag.MatchesAny] are one list.
func FuzzMatches(f *testing.F) {
	for _, seed := range [][2]string{
		{tagA, tagA}, {`W/"a"`, tagA}, {tagA, `W/"a"`}, {"*", tagA}, {`"a", W/"b"`, tagB}, {"", tagA},
		{",,", ""}, {` W/"a" ,`, tagA}, {tagA, tagB}, {"W/W/a", "W/a"}, {"W/", ""}, {" *", "x"},
	} {
		f.Add(seed[0], seed[1])
	}

	f.Fuzz(func(t *testing.T, header, tag string) {
		if strings.TrimPrefix(tag, "W/") == "" {
			return // no entity tag is empty: the callers never ask (Revalidate refuses an empty tag)
		}

		got := etag.Matches(header, tag)

		require.Equal(t, refMatches(header, tag), got, "the reference gives another answer")
		require.Equal(
			t,
			got,
			etag.Matches(header, "W/"+strings.TrimPrefix(tag, "W/")),
			"the weak prefix of the tag changes the answer",
		)
		require.True(t, etag.Matches("*", tag), "star matches any tag")
		require.Equal(t, got, etag.MatchesAny([]string{header}, tag))
		require.Equal(t, got, etag.MatchesAny([]string{`"zz"`, header}, tag) || etag.Matches(`"zz"`, tag))

		// a header of one item that is a different tag never matches
		if !strings.Contains(header, ",") && refOpaque(header) != "*" {
			require.Equal(t, refOpaque(header) == strings.TrimPrefix(tag, "W/"), got, "a different tag matched")
		}
	})
}

// validatorScript is what a fuzz iteration tells the handler: the tag it names and the body it answers with.
type validatorScript struct {
	tag  string
	body []byte
	// leak makes the handler write a body to its 304.
	leak bool
}

// newScriptAPI serves the script on every method, with the validator or without.
func newScriptAPI(script *validatorScript, withValidator bool) http.Handler {
	mux := http.NewServeMux()
	cfg := huma.DefaultConfig("fuzz", "1.0.0")
	cfg.OpenAPIPath, cfg.DocsPath, cfg.SchemasPath = "", "", ""
	api := humago.New(mux, cfg)

	var mws huma.Middlewares
	if withValidator {
		mws = huma.Middlewares{etag.Validator()}
	}

	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		huma.Register(api, huma.Operation{OperationID: "op-" + method, Method: method, Path: "/x", Middlewares: mws},
			func(ctx context.Context, _ *struct{}) (*huma.StreamResponse, error) {
				matched := etag.Revalidate(ctx, script.tag)

				return &huma.StreamResponse{Body: func(hc huma.Context) {
					if matched {
						hc.SetStatus(http.StatusNotModified)

						if script.leak {
							_, _ = hc.BodyWriter().Write(script.body)
						}

						return
					}

					hc.SetStatus(http.StatusOK)
					_, _ = hc.BodyWriter().Write(script.body)
				}}, nil
			})
	}

	return mux
}

// FuzzValidator checks the validator for any method, header and handler script: a 304 never has a body, a 200 has the
// body of the same handler without the middleware byte for byte, and the tag goes with a 200 and a 304 only.
func FuzzValidator(f *testing.F) {
	f.Add(uint8(0), `"v1"`, `"v1"`, `"v1"`, "body", false)
	f.Add(uint8(1), "*", `"v1"`, "", "x", true)
	f.Add(uint8(2), `W/"v1"`, `"v1"`, `"v1"`, "", true)
	f.Add(uint8(3), `"a", "v1"`, `"v1"`, `"v1"`, "payload", false)
	f.Add(uint8(4), "", `"v1"`, `"v1"`, "payload", true)
	f.Add(uint8(0), `"v0"`, `"v1"`, "", "payload", true)

	methods := []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}

	f.Fuzz(func(t *testing.T, which uint8, header, tag, second, body string, leak bool) {
		script := &validatorScript{tag: tag, body: []byte(body), leak: leak}
		method := methods[int(which)%len(methods)]

		serve := func(h http.Handler, withHeader bool) *httptest.ResponseRecorder {
			req := httptest.NewRequestWithContext(t.Context(), method, "/x", http.NoBody)
			if withHeader {
				req.Header.Add("If-None-Match", header)
				req.Header.Add("If-None-Match", second)
			}

			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			return rec
		}

		plain := serve(newScriptAPI(script, false), true)
		require.Equal(t, http.StatusOK, plain.Code, "without the middleware the handler never matches")

		got := serve(newScriptAPI(script, true), true)
		wantHeld := tag != "" && etag.MatchesAny([]string{header, second}, tag)

		if wantHeld {
			assert.Equal(t, http.StatusNotModified, got.Code)
			assert.Empty(t, got.Body.Bytes(), "a 304 has no body")
			assert.Equal(t, tag, got.Header().Get("ETag"))

			return
		}

		assert.Equal(t, http.StatusOK, got.Code)
		assert.Equal(
			t,
			plain.Body.Bytes(),
			got.Body.Bytes(),
			"a 200 is byte for byte the answer without the middleware",
		)

		if tag != "" {
			assert.Equal(t, tag, got.Header().Get("ETag"))
		} else {
			assert.Empty(t, got.Header().Get("ETag"))
		}

		assert.Empty(t, plain.Header().Get("ETag"))
	})
}
