package etag_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/danielgtaylor/huma/v2/humatest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/etag"
)

// refOpaque is the reference of the weak comparison of RFC 9110 section 13.1.2, written apart from the code: an item
// loses its optional white space (a space or a tab) and one "W/" prefix.
func refOpaque(item string) string {
	item = strings.Trim(item, " \t")

	return strings.TrimPrefix(item, "W/")
}

// refItems is the reference of the list of If-None-Match, written apart from the code: it splits the value into its
// items the way the grammar of RFC 9110 section 13.1.2 does: an entity tag in double quotes may hold commas and stars,
// white space and commas between items are skipped, an entity tag that is never closed ends the list, and an item with
// junk after its closing quote is dropped.
func refItems(header string) []string {
	var items []string

	for rest := header; ; {
		rest = strings.TrimLeft(rest, " \t,")
		if rest == "" {
			return items
		}

		rest = strings.TrimPrefix(rest, "W/")

		if !strings.HasPrefix(rest, `"`) {
			token, tail, _ := strings.Cut(rest, ",")
			items = append(items, strings.TrimRight(token, " \t"))
			rest = tail

			continue
		}

		closing := strings.Index(rest[1:], `"`)
		if closing < 0 {
			return items
		}

		entity, tail := rest[:closing+2], strings.TrimLeft(rest[closing+2:], " \t")
		if tail != "" && tail[0] != ',' {
			_, tail, _ = strings.Cut(tail, ",")
		} else {
			items = append(items, entity)
		}

		rest = tail
	}
}

// refMatches is the reference of [etag.Matches]: any item of the list is "*" or is the opaque tag of the entity tag.
func refMatches(header, tag string) bool {
	want := strings.TrimPrefix(tag, "W/")

	for _, item := range refItems(header) {
		if item == "*" || item == want {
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
		require.Equal(t, got || etag.Matches(`"zz"`, tag), etag.MatchesAny([]string{`"zz"`, header}, tag))

		// a header of one unquoted item that is a different tag never matches
		if !strings.ContainsAny(header, `,"`) && refOpaque(header) != "*" {
			require.Equal(t, refOpaque(header) == strings.TrimPrefix(tag, "W/"), got, "a different tag matched")
		}
	})
}

// fuzzMethods are the methods the validator is fuzzed on.
func fuzzMethods() []string {
	return []string{
		http.MethodGet,
		http.MethodHead,
		http.MethodPost,
		http.MethodPut,
		http.MethodPatch,
		http.MethodDelete,
	}
}

// validatorScript is what a fuzz iteration tells the handler: the tag it names and the body it answers with.
type validatorScript struct {
	tag  string
	body []byte
	// leak makes the handler write a body to its 304.
	leak bool
	// start is how the answer begins: 0 sets its status, 1 writes before any status, 2 flushes and then writes, 3
	// flushes and nothing else (the server-sent events shape: the status is never set by the handler).
	start uint8
}

// implicitStart answers without setting a status: the first write or flush is what starts the answer.
func implicitStart(hc huma.Context, script *validatorScript) {
	w := hc.BodyWriter()

	if script.start >= 2 {
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	}

	if script.start != 3 {
		_, _ = w.Write(script.body)
	}
}

// newScriptAPI serves the script on every method, with the validator or without.
func newScriptAPI(script *validatorScript, withValidator bool, opts ...etag.Option) http.Handler {
	mux := http.NewServeMux()
	cfg := huma.DefaultConfig("fuzz", "1.0.0")
	cfg.OpenAPIPath, cfg.DocsPath, cfg.SchemasPath = "", "", ""
	api := humago.New(mux, cfg)

	var mws huma.Middlewares

	if withValidator {
		validator, err := etag.Validator(opts...)
		if err != nil {
			panic(err)
		}

		mws = huma.Middlewares{validator}
	}

	for _, method := range fuzzMethods() {
		huma.Register(api, huma.Operation{OperationID: "op-" + method, Method: method, Path: "/x", Middlewares: mws},
			func(ctx context.Context, _ *struct{}) (*huma.StreamResponse, error) {
				matched := etag.Revalidate(ctx, script.tag)

				return &huma.StreamResponse{Body: func(hc huma.Context) {
					if script.start != 0 {
						implicitStart(hc, script)

						return
					}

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
	f.Add(uint8(0), `"v1"`, `"v1"`, `"v1"`, "body", false, uint8(0), uint8(0))
	f.Add(uint8(1), "*", `"v1"`, "", "x", true, uint8(1), uint8(0))
	f.Add(uint8(2), `W/"v1"`, `"v1"`, `"v1"`, "", true, uint8(0), uint8(0))
	f.Add(uint8(3), `"a", "v1"`, `"v1"`, `"v1"`, "payload", false, uint8(1), uint8(0))
	f.Add(uint8(4), "", `"v1"`, `"v1"`, "payload", true, uint8(0), uint8(0))
	f.Add(uint8(5), "*", `"v1"`, `"v1"`, "payload", true, uint8(0), uint8(0))
	f.Add(uint8(2), "*", `"v1"`, `"v1"`, "payload", true, uint8(0b100), uint8(0))
	f.Add(uint8(3), "*", `"v1"`, `"v1"`, "payload", true, uint8(0b100), uint8(0))
	f.Add(uint8(0), `"v0"`, `"v1"`, "", "payload", true, uint8(0), uint8(0))
	f.Add(uint8(0), `"v1"`, `"v1"`, `"v1"`, "payload", false, uint8(0), uint8(2))
	f.Add(uint8(0), `"v0"`, `"v1"`, `"v1"`, "payload", false, uint8(0), uint8(2))
	f.Add(uint8(1), `"v1"`, `"v1"`, `"v1"`, "payload", false, uint8(0), uint8(3))
	f.Add(uint8(0), `"v0"`, `"v1"`, `"v1"`, "payload", false, uint8(0), uint8(3))
	f.Add(uint8(0), `"v1"`, `"v1"`, `"v1"`, "payload", false, uint8(0), uint8(1))
	f.Add(uint8(0), "*", "\"a\r\nX-Evil: 1\"", `"v1"`, "payload", false, uint8(0), uint8(0))
	f.Add(uint8(0), "*", `a"b`, `"v1"`, "payload", false, uint8(0), uint8(2))

	methods := fuzzMethods()

	f.Fuzz(func(t *testing.T, which uint8, header, tag, second, body string, leak bool, named, start uint8) {
		script := &validatorScript{tag: tag, body: []byte(body), leak: leak, start: start % 4}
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

		// named is a bit set of the methods the consumer opts in: none is the default, GET and HEAD only
		var (
			opts    []etag.Option
			optedIn []string
			allowed = map[string]bool{http.MethodGet: true, http.MethodHead: true}
		)

		named &= 1<<len(methods) - 1 // only the bits of methods name one

		if named != 0 {
			allowed = map[string]bool{}

			for i, name := range methods {
				if named&(1<<i) != 0 {
					optedIn = append(optedIn, name)
					allowed[name] = true
				}
			}

			opts = append(opts, etag.WithMethods(optedIn...))
		}

		if !entityTag(tag) {
			// a tag that is no entity tag names nothing: no header, no 304
			tag = ""
			script.tag = ""
		}

		got := serve(newScriptAPI(script, true, opts...), true)
		// with the default options no method but GET and HEAD takes a 304; with the opt-in exactly the named ones can
		wantHeld := tag != "" && allowed[method] && etag.MatchesAny([]string{header, second}, tag)

		if wantHeld {
			assert.Equal(t, http.StatusNotModified, got.Code)
			assert.Empty(t, got.Body.Bytes(), "a 304 has no body")
			assert.Equal(t, tag, got.Result().Header.Get("ETag"))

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
			assert.Equal(t, tag, got.Result().Header.Get("ETag"), "a started 2xx answer carries the tag it named")
		} else {
			assert.Empty(t, got.Result().Header.Get("ETag"))
		}

		assert.Empty(t, plain.Header().Get("ETag"))
	})
}

// entityTag is the oracle of a valid entity tag of RFC 9110 section 8.8.3: an optional W/, then a double quoted run of
// bytes that are not a quote, a space, a control character or DEL.
func entityTag(tag string) bool {
	body, ok := strings.CutPrefix(strings.TrimPrefix(tag, "W/"), `"`)
	if !ok {
		return false
	}

	body, ok = strings.CutSuffix(body, `"`)
	if !ok {
		return false
	}

	return !strings.ContainsFunc(body, func(r rune) bool { return r <= ' ' || r == '"' || r == 0x7f })
}

// FuzzBodyTag checks that the tag of any body is an entity tag by the grammar of RFC 9110 section 8.8.3 written apart
// from the code (a double quote, bytes of 0x21, 0x23 to 0x7E and 0x80 to 0xFF, a double quote), and that a validator
// takes it as the tag of an answer: a request that holds it gets a 304.
func FuzzBodyTag(f *testing.F) {
	f.Add([]byte(""))
	f.Add([]byte("body"))
	f.Add([]byte("\"\r\n,*W/"))

	f.Fuzz(func(t *testing.T, body []byte) {
		tag := etag.BodyTag(body)

		require.GreaterOrEqual(t, len(tag), 2)
		assert.Equal(t, byte('"'), tag[0])
		assert.Equal(t, byte('"'), tag[len(tag)-1])

		for i := 1; i < len(tag)-1; i++ {
			c := tag[i]
			assert.True(t, c == 0x21 || (c >= 0x23 && c <= 0x7e) || c >= 0x80, "byte %#x at %d", c, i)
		}

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/x", http.NoBody)
		req.Header.Set("If-None-Match", tag)

		policy, err := etag.NewPolicy()
		require.NoError(t, err)

		hctx := humatest.NewContext(&huma.Operation{OperationID: "x", Path: "/x"}, req, httptest.NewRecorder())
		held := false

		policy.Serve(hctx.Context(), hctx, func(c huma.Context) { held = etag.Revalidate(c.Context(), tag) })
		assert.True(t, held)
	})
}
