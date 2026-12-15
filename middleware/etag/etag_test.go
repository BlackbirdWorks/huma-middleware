package etag_test

import (
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/danielgtaylor/huma/v2/humatest"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/compression"
	"github.com/blackbirdworks/huma-middleware/middleware/etag"
	"github.com/blackbirdworks/huma-middleware/testhelpers/httpserver"
)

const (
	// eventBody is what a stream writes.
	eventBody = "event"
	// flushController is the row that flushes first through [http.NewResponseController], flushPlain the one that
	// flushes first through [http.Flusher].
	flushController = "controller"
	flushPlain      = "plain"
	tag             = `"12-abc"`
	tagA            = `"a"`
	tagB            = `"b"`
	tagV1           = `"v1"`
	// tagComma is an entity tag whose opaque part holds a comma.
	tagComma = `"a,b"`
	docPath  = "/doc"
	docBody  = `{"name":"x"}` + "\n"
	opID     = "doc"
)

// document is the output of the operation the validator is tested with.
type document struct {
	Body struct {
		Name string `json:"name"`
	}
	Status int
}

// the adapters the operations are served under.
const (
	adapterGo  = "go"
	adapterChi = "chi"
)

// newAPI serves one operation, /doc, behind a huma API of the adapter, with the middleware.
func newAPI(
	adapter, method string, handler func(context.Context, *struct{}) (*document, error), mws ...etag.Middleware,
) http.Handler {
	cfg := huma.DefaultConfig("test", "1.0.0")
	cfg.OpenAPIPath, cfg.DocsPath, cfg.SchemasPath = "", "", ""
	cfg.CreateHooks = nil
	op := huma.Operation{OperationID: opID, Method: method, Path: docPath, Middlewares: mws}

	if adapter == adapterChi {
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
		{name: "comma inside the tag", ifNoneMatch: tagComma, tag: tagComma, want: true},
		{name: "comma inside the tag, in a list", ifNoneMatch: `"x", W/"a,b", "y"`, tag: tagComma, want: true},
		{name: "fragment of a tag with a comma", ifNoneMatch: tagComma, tag: `"a"`, want: false},
		{name: "star inside a quoted tag is no wildcard", ifNoneMatch: `"a,*,b"`, tag: tagV1, want: false},
		{name: "star as a tag is no wildcard", ifNoneMatch: `"*"`, tag: tagV1, want: false},
		{name: "quote that is never closed", ifNoneMatch: `"x, v1`, tag: tagV1, want: false},
		{name: "tag after an unquoted item", ifNoneMatch: "abc , " + tagV1, tag: tagV1, want: true},
		{name: "weak prefix alone", ifNoneMatch: "W/", tag: tagV1, want: false},
		{name: "quote that is never closed, after a match", ifNoneMatch: tagV1 + `, "x`, tag: tagV1, want: true},
		{name: "junk after a tag", ifNoneMatch: `"a"x, ` + tagV1, tag: `"a"x`, want: false},
		{name: "junk after a tag, the next item", ifNoneMatch: `"a"x, ` + tagV1, tag: tagV1, want: true},
		{name: "tabs around the items", ifNoneMatch: "\t" + tagV1 + "\t,\t" + tagA, tag: tagA, want: true},
		{name: "other white space is no separator", ifNoneMatch: "\u00a0*", tag: tagV1, want: false},
		{name: "a million quotes", ifNoneMatch: strings.Repeat(`"`, 1<<20), tag: tagV1, want: false},
		{name: "a million unterminated items", ifNoneMatch: strings.Repeat(`"a`, 1<<19), tag: tagV1, want: false},
		{name: "a million commas", ifNoneMatch: strings.Repeat(",", 1<<20) + tagV1, tag: tagV1, want: true},
		{name: "a million junk items", ifNoneMatch: strings.Repeat(`"a"x,`, 1<<18) + tagV1, tag: tagV1, want: true},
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
		{name: "1000 lines of 8 KB, no member matches", lines: hugeLines(`"x"`), want: false},
		{name: "1000 lines of 8 KB, the last has the tag", lines: hugeLines(tag), want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, etag.MatchesAny(tt.lines, tag))
		})
	}
}

// hugeLines is a header of 1000 lines of 8 KB, each a list of tags of which none matches, and the last line ends with
// last.
func hugeLines(last string) []string {
	filler := strings.Repeat(`"a", `, 8<<10/len(`"a", `))
	lines := make([]string, 1000)

	for i := range lines {
		lines[i] = filler + `"b"`
	}

	lines[len(lines)-1] = filler + last

	return lines
}

// validatorCase is one request to the operation of [TestValidator], and the answer it must get.
type validatorCase struct {
	name     string
	method   string
	tag      string
	second   string
	wantBody string
	wantETag string
	// flush is how a stream starts: "" writes and then flushes, flushPlain flushes first through http.Flusher,
	// flushController flushes first through http.NewResponseController.
	flush string
	// compress puts the compression middleware "outside" the validator, or "inside" it; "" has none.
	compress    string
	ifNoneMatch []string
	methods     []string
	status      int
	wantStatus  int
	wantBuilt   int
	failing     bool
	probe       bool
	stream      bool
	// early sends 102 and 103 informational statuses (the last twice) through the context before the stream starts its
	// answer.
	early bool
	// h2 serves the stream over TLS with HTTP/2.
	h2 bool
	// switching ends the stream's answer with status 101 and writes the body after it.
	switching bool
	// empty makes the stream callback return without writing or setting a status.
	empty bool
	// unwrap makes the stream try every way to the writer behind the validator, and write what it reached.
	unwrap bool
	// again names a second tag after the first call of the handler (second).
	again bool
	// ignoreHeld makes the handler answer with its status even when the request holds the tag.
	ignoreHeld bool
}

// validatorCases are the rows of [TestValidator].
func validatorCases() []validatorCase {
	return slices.Concat(
		streamStartCases(),
		h2Cases(),
		refusedTagCases(),
		tagGrammarCases(),
		earlyHintCases(),
		[]validatorCase{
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
			{
				name:        "a tag with a comma",
				tag:         tagComma,
				ifNoneMatch: []string{tagComma},
				wantStatus:  304,
				wantETag:    tagComma,
			},
			{
				name: "a comma that is no separator", tag: tagV1, ifNoneMatch: []string{`"a,*,b"`}, wantStatus: 200,
				wantBody: docBody, wantETag: tagV1, wantBuilt: 1,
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
			{
				name: "created answer that holds the tag is no 304", tag: tagV1, status: 201, ignoreHeld: true,
				ifNoneMatch: []string{tagV1}, wantStatus: 201, wantBody: docBody, wantBuilt: 1,
			},
			{
				name: "no content answer that holds the tag is no 304", tag: tagV1, status: 204, ignoreHeld: true,
				ifNoneMatch: []string{tagV1}, wantStatus: 204, wantBuilt: 1,
			},
			{
				name: "no content answer carries no tag", tag: tagV1, status: 204, ignoreHeld: true, wantStatus: 204,
				wantBuilt: 1,
			},
			{
				name: "a post that holds the tag is no 304", method: http.MethodPost, tag: tagV1,
				ifNoneMatch: []string{tagV1}, wantStatus: 200, wantBody: docBody, wantETag: tagV1, wantBuilt: 1,
			},
			{
				name: "a put with star is no 304", method: http.MethodPut, tag: tagV1,
				ifNoneMatch: []string{"*"}, wantStatus: 200, wantBody: docBody, wantETag: tagV1, wantBuilt: 1,
			},
			{
				name: "a delete is no 304", method: http.MethodDelete, tag: tagV1,
				ifNoneMatch: []string{tagV1}, wantStatus: 200, wantBody: docBody, wantETag: tagV1, wantBuilt: 1,
			},
			{
				name: "a patch is no 304", method: http.MethodPatch, tag: tagV1,
				ifNoneMatch: []string{tagV1}, wantStatus: 200, wantBody: docBody, wantETag: tagV1, wantBuilt: 1,
			},
			{
				name: "a head that holds the tag", method: http.MethodHead, tag: tagV1, ifNoneMatch: []string{tagV1},
				wantStatus: 304, wantETag: tagV1,
			},
			{
				name: "a stream that writes before any status carries the tag and flushes", tag: tagV1, stream: true,
				wantStatus: 200, wantBody: eventBody, wantETag: tagV1, wantBuilt: 1,
			},
			{
				name: "a stream that writes before any status, no tag", stream: true,
				wantStatus: 200, wantBody: eventBody, wantBuilt: 1,
			},
			{
				name: "a context derived before the status, and a body writer taken before it", tag: tagV1,
				ifNoneMatch: []string{tagV1}, wantStatus: 304, wantETag: tagV1, probe: true,
			},
		},
	)
}

// h2Cases are the stream rows over HTTP/2: every way to start, for GET and HEAD, held and not held. A 304 is the
// headers with the end of the stream on them, no data frame and no length of the body that is not sent.
func h2Cases() []validatorCase {
	cases := make([]validatorCase, 0, 12)

	for _, flush := range []string{"", flushPlain, flushController} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			for _, held := range []bool{false, true} {
				row := validatorCase{
					name:   "h2 stream " + method + " flush " + flush,
					method: method, tag: tagV1, stream: true, flush: flush, h2: true,
					wantStatus: http.StatusOK, wantETag: tagV1, wantBuilt: 1,
				}
				if method == http.MethodGet {
					row.wantBody = eventBody
				}

				if held {
					row.name += " held"
					row.ifNoneMatch = []string{tagV1}
					row.wantStatus, row.wantBody = http.StatusNotModified, ""
				}

				cases = append(cases, row)
			}
		}
	}

	return append(cases, validatorCase{
		name: "h2 early hints then the tag", tag: tagV1, stream: true, h2: true, early: true,
		ifNoneMatch: []string{tagV1}, wantStatus: 304, wantETag: tagV1, wantBuilt: 1,
	})
}

// tagGrammarCases are the rows of the entity tag of RFC 9110 section 8.8.3, the one that a later call names, and the
// statuses that end the answer or start nothing.
func tagGrammarCases() []validatorCase {
	obsText := "\"caf\xe9\xff\""
	long := `"` + strings.Repeat("a", 8<<10) + `"`

	refused := func(name, tag string) validatorCase {
		return validatorCase{
			name:        "refused " + name,
			tag:         tag,
			ifNoneMatch: []string{"*"},
			wantStatus:  200,
			wantBody:    docBody,
			wantBuilt:   1,
		}
	}

	return []validatorCase{
		{
			name: "a tag of obs-text goes out as it is", tag: obsText, ifNoneMatch: []string{obsText}, wantStatus: 304,
			wantETag: obsText,
		},
		{
			name: "a weak tag of obs-text", tag: "W/" + obsText, ifNoneMatch: []string{obsText}, wantStatus: 304,
			wantETag: "W/" + obsText,
		},
		{
			name: "a tag of 8 KB is accepted", tag: long, ifNoneMatch: []string{long}, wantStatus: 304, wantETag: long,
		},
		{
			name: "the empty tag is a tag", tag: `""`, ifNoneMatch: []string{`""`}, wantStatus: 304, wantETag: `""`,
		},
		refused("a lower case weak mark", `w/"a"`),
		refused("a doubled weak mark", `W/W/"a"`),
		refused("a space after the weak mark", `W/ "a"`),
		refused("a tab inside", "\"a\tb\""),
		refused("a quote that is not the last byte", `"a"b`),
		{
			// a handler bug (a second call with no valid tag) must not keep the earlier tag for another content
			name: "an invalid second call takes the earlier tag back", tag: tagV1, again: true, second: "oops",
			ifNoneMatch: []string{tagV1}, wantStatus: 200, wantBody: docBody, wantBuilt: 1,
		},
		{
			name: "an empty second call takes the earlier tag back", tag: tagV1, again: true, second: "",
			ifNoneMatch: []string{tagV1}, wantStatus: 200, wantBody: docBody, wantBuilt: 1,
		},
		{
			name: "a second tag replaces the first, the first held", tag: tagV1, again: true, second: tagA,
			ifNoneMatch: []string{tagV1}, wantStatus: 200, wantBody: docBody, wantETag: tagA, wantBuilt: 1,
		},
		{
			name: "a second tag replaces the first, the second held", tag: tagV1, again: true, second: tagA,
			ifNoneMatch: []string{tagA}, wantStatus: 304, wantETag: tagA,
		},
		{
			// 101 is the final status of the exchange: the validator starts no answer of its own after it
			name: "a stream that switches protocols", tag: tagV1, stream: true, switching: true,
			ifNoneMatch: []string{tagV1}, wantStatus: 101, wantBuilt: 1,
		},
		{
			name: "an empty stream with a tag", tag: tagV1, stream: true, empty: true, wantStatus: 200, wantETag: tagV1,
			wantBuilt: 1,
		},
		{
			name: "an empty stream with a held tag", tag: tagV1, stream: true, empty: true,
			ifNoneMatch: []string{tagV1}, wantStatus: 304, wantETag: tagV1, wantBuilt: 1,
		},
		{
			name: "an empty stream with no tag", stream: true, empty: true, wantStatus: 200, wantBuilt: 1,
		},
		{
			name: "a stream that reaches the writer behind through Unwrap", tag: tagV1, stream: true, unwrap: true,
			wantStatus: 200, wantBody: "true", wantETag: tagV1, wantBuilt: 1,
		},
	}
}

// refusedTagCases are the rows of a handler that names something that is no entity tag: it goes out as no header, and a
// request that holds "anything" ("*") gets the 200 of the handler (a weak tag is one, and the one valid row here).
func refusedTagCases() []validatorCase {
	refused := func(name, tag string) validatorCase {
		return validatorCase{
			name: "refused " + name, tag: tag, ifNoneMatch: []string{"*"},
			wantStatus: 200, wantBody: docBody, wantBuilt: 1,
		}
	}

	return []validatorCase{
		refused("a tag with a line break", "\"a\r\nX-Evil: 1\""),
		refused("a tag with a bare line feed", "\"a\nb\""),
		refused("a tag with a quote inside", `"a"b"`),
		refused("a tag with no quotes", "abc"),
		refused("a tag with a space", `"a b"`),
		refused("a tag with a control byte", "\"a\x00b\""),
		refused("a tag with DEL", "\"a\x7fb\""),
		refused("a lone quote", `"`),
		refused("a weak mark only", "W/"),
		refused("a weak mark and no quotes", "W/abc"),
		{
			name: "weak tag", tag: `W/"v1"`, ifNoneMatch: []string{tagV1}, wantStatus: 304, wantETag: `W/"v1"`,
		},
	}
}

// earlyHintCases are the stream rows that send 103 Early Hints through the context before the answer starts: the hints
// start nothing, so the tag and the 304 are still decided at the first write.
func earlyHintCases() []validatorCase {
	return []validatorCase{
		{
			name: "a stream after early hints carries the tag", tag: tagV1, stream: true, early: true,
			wantStatus: 200, wantBody: eventBody, wantETag: tagV1, wantBuilt: 1,
		},
		{
			name: "a stream after early hints that holds the tag", tag: tagV1, stream: true, early: true,
			ifNoneMatch: []string{tagV1}, wantStatus: 304, wantETag: tagV1, wantBuilt: 1,
		},
		{
			name:        "a head stream after early hints that holds the tag",
			method:      http.MethodHead,
			tag:         tagV1,
			stream:      true,
			early:       true,
			ifNoneMatch: []string{tagV1},
			wantStatus:  304,
			wantETag:    tagV1,
			wantBuilt:   1,
		},
	}
}

// streamStartCases are the stream rows that start an answer without a status, as server-sent events do: the first
// flush (or write) commits the headers, so the tag and the 304 must be decided there. Every way to start, for GET and
// HEAD, held and not held, with the compression middleware outside, inside or absent.
func streamStartCases() []validatorCase {
	cases := make([]validatorCase, 0, 36)

	for _, flush := range []string{"", flushPlain, flushController} {
		for _, compress := range []string{"", "outside", "inside"} {
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				for _, held := range []bool{false, true} {
					row := validatorCase{
						name:   strings.TrimSpace("stream " + method + " flush " + flush + " compression " + compress),
						method: method, tag: tagV1, stream: true, flush: flush, compress: compress,
						wantStatus: http.StatusOK, wantETag: tagV1, wantBuilt: 1,
					}
					if method == http.MethodGet {
						row.wantBody = eventBody
					}

					if held {
						row.name += " held"
						row.ifNoneMatch = []string{tagV1}
						row.wantStatus, row.wantBody = http.StatusNotModified, ""
					}

					cases = append(cases, row)
				}
			}
		}
	}

	return cases
}

// methodValidatorCases are the rows of [TestWithMethods]: what the methods that the consumer names change.
func methodValidatorCases() []validatorCase {
	read := []string{http.MethodGet, http.MethodHead, http.MethodPost}

	return []validatorCase{
		{
			name: "a named post is a 304", method: http.MethodPost, tag: tagV1, methods: read,
			ifNoneMatch: []string{tagV1}, wantStatus: 304, wantETag: tagV1,
		},
		{
			name: "a put that is not named is no 304", method: http.MethodPut, tag: tagV1, methods: read,
			ifNoneMatch: []string{"*"}, wantStatus: 200, wantBody: docBody, wantETag: tagV1, wantBuilt: 1,
		},
		{
			name: "a get that is not named is no 304", tag: tagV1, methods: []string{http.MethodPost},
			ifNoneMatch: []string{tagV1}, wantStatus: 200, wantBody: docBody, wantETag: tagV1, wantBuilt: 1,
		},
		{
			name: "a named get is a 304", tag: tagV1, methods: read,
			ifNoneMatch: []string{tagV1}, wantStatus: 304, wantETag: tagV1,
		},
		{
			name: "a named put is a 304", method: http.MethodPut, tag: tagV1, methods: []string{http.MethodPut},
			ifNoneMatch: []string{"*"}, wantStatus: 304, wantETag: tagV1,
		},
	}
}

// TestValidator checks the middleware of an operation whose handler names the tag of its answer, under two adapters:
// the tag goes with a 200 and a 304 only, a 304 has no body, the handler builds nothing for a request that holds the
// tag, for GET and HEAD and for no other method.
func TestValidator(t *testing.T) {
	t.Parallel()

	for _, adapter := range []string{adapterGo, adapterChi} {
		for _, tt := range validatorCases() {
			t.Run(adapter+" "+tt.name, func(t *testing.T) {
				t.Parallel()

				checkValidatorCase(t, adapter, tt)
			})
		}
	}
}

// TestWithMethods checks the methods that can take a 304 under two adapters, and the options that are refused.
func TestWithMethods(t *testing.T) {
	t.Parallel()

	for _, adapter := range []string{adapterGo, adapterChi} {
		for _, tt := range methodValidatorCases() {
			t.Run(adapter+" "+tt.name, func(t *testing.T) {
				t.Parallel()

				checkValidatorCase(t, adapter, tt)
			})
		}
	}

	all := []string{
		http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete,
		http.MethodConnect, http.MethodOptions, http.MethodTrace,
	}

	policies := []struct {
		name     string
		method   string
		methods  []string
		wantErr  bool
		wantHeld bool
	}{
		{name: "every standard method is accepted", method: http.MethodGet, methods: all, wantHeld: true},
		{name: "a method that is no standard one holds nothing", method: "PROPFIND", methods: []string{http.MethodGet}},
		{name: "refused empty list", wantErr: true},
		{name: "refused lower case", methods: []string{"post"}, wantErr: true},
		{name: "refused unknown token", methods: []string{http.MethodGet, "PROPFIND"}, wantErr: true},
		{name: "refused empty token", methods: []string{""}, wantErr: true},
	}

	for _, tt := range policies {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			policy, err := etag.NewPolicy(etag.WithMethods(tt.methods...))
			if tt.wantErr {
				require.ErrorIs(t, err, etag.ErrMethods)

				mw, verr := etag.Validator(etag.WithMethods(tt.methods...))
				require.ErrorIs(t, verr, etag.ErrMethods)
				assert.Nil(t, mw)

				return
			}

			require.NoError(t, err)

			req := httptest.NewRequestWithContext(t.Context(), tt.method, docPath, http.NoBody)
			req.Header.Set("If-None-Match", "*")

			held := !tt.wantHeld
			hctx := humatest.NewContext(&huma.Operation{OperationID: opID, Path: docPath}, req, httptest.NewRecorder())
			policy.Serve(hctx.Context(), hctx, func(c huma.Context) { held = etag.Revalidate(c.Context(), tagV1) })
			assert.Equal(t, tt.wantHeld, held)
		})
	}
}

// checkValidatorCase serves one row under one adapter and compares the whole answer.
func checkValidatorCase(t *testing.T, adapter string, tt validatorCase) {
	t.Helper()

	if tt.stream {
		checkStreamCase(t, adapter, tt)

		return
	}

	run := script{
		method: tt.method, tag: tt.tag, status: tt.status, failing: tt.failing, methods: tt.methods, again: tt.again,
		second: tt.second, ignoreHeld: tt.ignoreHeld,
	}
	if tt.probe {
		run.seen = new(int)
	}

	handler := scriptedAPI(adapter, &run)

	method := tt.method
	if method == "" {
		method = http.MethodGet
	}

	req := httptest.NewRequestWithContext(t.Context(), method, docPath, http.NoBody)
	for _, line := range tt.ifNoneMatch {
		req.Header.Add("If-None-Match", line)
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	want := answer{status: tt.wantStatus, body: tt.wantBody, etag: tt.wantETag, built: tt.wantBuilt}
	got := answer{
		status: rec.Code,
		body:   rec.Body.String(),
		etag:   rec.Header().Get("ETag"),
		built:  run.built,
	}

	if tt.probe {
		want.seen = tt.wantStatus // the context in front sees the status of the answer
		got.seen = *run.seen
	}

	assert.Equal(t, want, got)
}

// answer is what a request got: the status, the body, the tag, how often the handler built its answer, and the
// status that the context in front of the handler saw.
type answer struct {
	body   string
	value  string
	etag   string
	status int
	built  int
	seen   int
}

// script is what the handler of the operation does: the method it is served on, the tag it names, the status it
// answers with, whether it fails after naming the tag, and how often it built its answer. A middleware that derives its
// context and takes the body writer before the handler runs is added when seen is set: it records the status that
// its own context shows after the handler, and then writes to the writer it took.
type script struct {
	seen    *int
	method  string
	tag     string
	second  string
	methods []string
	status  int
	built   int
	failing bool
	again   bool
	// ignoreHeld answers with the status even when the request holds the tag.
	ignoreHeld bool
}

// scriptedAPI serves a handler that names the tag, answers 304 when the request holds it, and else builds its answer
// (counted in built): the answer of the status, or an error when failing.
func scriptedAPI(adapter string, sc *script) http.Handler {
	method := sc.method
	if method == "" {
		method = http.MethodGet
	}

	var opts []etag.Option
	if sc.methods != nil {
		opts = append(opts, etag.WithMethods(sc.methods...))
	}

	validator, err := etag.Validator(opts...)
	if err != nil {
		panic(err)
	}

	mws := []etag.Middleware{validator}
	if sc.seen != nil {
		mws = append(mws, func(ctx huma.Context, next func(huma.Context)) {
			early := ctx.BodyWriter()

			next(huma.WithContext(ctx, ctx.Context()))

			*sc.seen = ctx.Status()
			_, _ = io.WriteString(early, "late")
		})
	}

	return newAPI(adapter, method, func(ctx context.Context, _ *struct{}) (*document, error) {
		// a handler that fails after it named the tag: the error answer must not carry it
		held := etag.Revalidate(ctx, sc.tag)
		if sc.again {
			held = etag.Revalidate(ctx, sc.second)
		}

		if held && !sc.failing && !sc.ignoreHeld {
			return &document{Status: http.StatusNotModified}, nil
		}

		sc.built++

		if sc.failing {
			return nil, huma.Error418Teapot("tea")
		}

		out := &document{Status: http.StatusOK}
		if sc.status != 0 {
			out.Status = sc.status
		}

		out.Body.Name = "x"

		return out, nil
	}, mws...)
}

// TestPolicy_Serve checks the middleware that is given the context of the request: the handler sees the value of that
// context, and the validator in it.
func TestPolicy_Serve(t *testing.T) {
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

			policy, err := etag.NewPolicy()
			require.NoError(t, err)

			seen := ""
			auth := func(ctx huma.Context, next func(huma.Context)) {
				policy.Serve(context.WithValue(ctx.Context(), ctxKey{}, "value"), ctx, next)
			}
			handler := newAPI(adapterGo, http.MethodGet, func(ctx context.Context, _ *struct{}) (*document, error) {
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

			assert.Equal(
				t,
				answer{status: tt.wantStatus, value: tt.wantSeen, etag: tagV1},
				answer{status: rec.Code, value: seen, etag: rec.Header().Get("ETag")},
			)
		})
	}

	checkFlushRows(t)
}

// plainWriter is a response writer that can not flush.
type plainWriter struct{ header http.Header }

func (w plainWriter) Header() http.Header       { return w.header }
func (plainWriter) Write(p []byte) (int, error) { return len(p), nil }
func (plainWriter) WriteHeader(int)             {}

// errFlushWriter is a response writer whose flush reports an error, as a connection that is gone does.
type errFlushWriter struct{ plainWriter }

var errFlush = errors.New("flush refused")

func (errFlushWriter) FlushError() error { return errFlush }

// checkFlushRows checks, for TestPolicy_Serve, that the body writer behind the validator flushes what the writer
// behind it can, and reports it when it can not.
func checkFlushRows(t *testing.T) {
	t.Helper()

	tests := []struct {
		name    string
		writer  func() http.ResponseWriter
		wantErr string
	}{
		{name: "a flusher", writer: func() http.ResponseWriter { return httptest.NewRecorder() }},
		{
			name:    "a flush that fails",
			writer:  func() http.ResponseWriter { return errFlushWriter{plainWriter{http.Header{}}} },
			wantErr: "flush refused",
		},
		{
			name:    "no flush",
			writer:  func() http.ResponseWriter { return plainWriter{http.Header{}} },
			wantErr: "etag: flush: feature not supported",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, docPath, http.NoBody)
			hctx := humatest.NewContext(&huma.Operation{OperationID: opID, Path: docPath}, req, tt.writer())
			policy, err := etag.NewPolicy()
			require.NoError(t, err)

			got := ""

			policy.Serve(hctx.Context(), hctx, func(c huma.Context) {
				flusher, ok := c.BodyWriter().(interface{ FlushError() error })
				require.True(t, ok)

				if flushErr := flusher.FlushError(); flushErr != nil {
					got = flushErr.Error()
				}
			})

			assert.Equal(t, tt.wantErr, got)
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

			assert.Equal(t, tt.want, etag.Revalidate(t.Context(), tt.tag))
		})
	}
}

// TestNewPolicy checks the construction of a policy: no option is the default, a valid list is accepted, an invalid one
// is [etag.ErrMethods].
func TestNewPolicy(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		wantErr string
		opts    []etag.Option
	}{
		{name: "default"},
		{name: "get and post", opts: []etag.Option{etag.WithMethods(http.MethodGet, http.MethodPost)}},
		{
			name:    "lower case",
			opts:    []etag.Option{etag.WithMethods("get")},
			wantErr: `etag: methods must be a non-empty list of standard upper case methods: "get"`,
		},
		{
			name:    "empty list",
			opts:    []etag.Option{etag.WithMethods()},
			wantErr: "etag: methods must be a non-empty list of standard upper case methods: empty list",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := etag.NewPolicy(tt.opts...)
			if tt.wantErr == "" {
				require.NoError(t, err)

				return
			}

			require.ErrorIs(t, err, etag.ErrMethods)
			assert.EqualError(t, err, tt.wantErr)
		})
	}
}

// streamAPI serves the stream operation of the row under the adapter, behind the middlewares.
func streamAPI(adapter, method string, mws huma.Middlewares, tt validatorCase) http.Handler {
	cfg := huma.DefaultConfig("test", "1.0.0")
	cfg.OpenAPIPath, cfg.DocsPath, cfg.SchemasPath = "", "", ""

	op := huma.Operation{OperationID: opID, Method: method, Path: docPath, Middlewares: mws}
	stream := func(ctx context.Context, _ *struct{}) (*huma.StreamResponse, error) {
		etag.Revalidate(ctx, tt.tag)

		return &huma.StreamResponse{Body: func(hc huma.Context) {
			if tt.empty {
				return
			}

			if tt.early {
				hc.SetStatus(http.StatusProcessing)
				hc.SetStatus(http.StatusEarlyHints)
				hc.SetStatus(http.StatusEarlyHints)
			}

			if tt.switching {
				hc.SetStatus(http.StatusSwitchingProtocols)
			}

			if tt.unwrap {
				_, _ = io.WriteString(hc.BodyWriter(), strconv.FormatBool(reachesWriter(adapter, hc)))

				return
			}

			streamBody(hc.BodyWriter(), tt.flush)
		}}, nil
	}

	if adapter == adapterChi {
		router := chi.NewMux()
		huma.Register(humachi.New(router, cfg), op, stream)

		return router
	}

	mux := http.NewServeMux()
	huma.Register(humago.New(mux, cfg), op, stream)

	return mux
}

// checkStreamCase serves a stream over a real server under the adapter of the row: the callback starts the answer as
// the row says without setting a status, and the client must get the headers that were committed (the tag, the 304 of
// a request that holds it, no body for it).
func checkStreamCase(t *testing.T, adapter string, tt validatorCase) {
	t.Helper()

	validator, err := etag.Validator()
	require.NoError(t, err)

	compressor, err := compression.New()
	require.NoError(t, err)

	mws := huma.Middlewares{validator}

	switch tt.compress {
	case "outside":
		mws = huma.Middlewares{compressor, validator}
	case "inside":
		mws = huma.Middlewares{validator, compressor}
	}

	method := tt.method
	if method == "" {
		method = http.MethodGet
	}

	handler := streamAPI(adapter, method, mws, tt)

	srv := httpserver.StartWith(t, handler, httpserver.Options{HTTP2: tt.h2})

	req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+docPath, http.NoBody)
	require.NoError(t, err)

	for _, line := range tt.ifNoneMatch {
		req.Header.Add("If-None-Match", line)
	}

	if tt.compress != "" {
		req.Header.Set("Accept-Encoding", "gzip")
	}

	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	if tt.h2 {
		client = srv.Client()
	}

	t.Cleanup(client.CloseIdleConnections)

	resp, err := client.Do(req)
	require.NoError(t, err)

	defer func() { _ = resp.Body.Close() }()

	var body io.Reader = resp.Body

	if resp.Header.Get("Content-Encoding") == "gzip" && tt.wantStatus != http.StatusNotModified &&
		method == http.MethodGet {
		zr, zerr := gzip.NewReader(resp.Body)
		require.NoError(t, zerr)

		body = zr
	}

	raw, err := io.ReadAll(body)
	require.NoError(t, err)

	// a compressed answer may weaken the tag: the validator is still the one the handler named
	gotTag := strings.TrimPrefix(resp.Header.Get("ETag"), "W/")

	assert.Equal(t,
		answer{status: tt.wantStatus, body: tt.wantBody, etag: tt.wantETag, built: 1},
		answer{status: resp.StatusCode, body: string(raw), etag: gotTag, built: 1},
	)

	checkHead(t, tt, resp)
}

// reachesWriter says whether a stream can reach the writer behind the validator by any road: the body writer is no
// response writer, hijacker or reader from, and the unwrap of the adapter does not get through the context.
func reachesWriter(adapter string, hc huma.Context) bool {
	w := hc.BodyWriter()
	_, readerFrom := w.(io.ReaderFrom)
	_, hijacker := w.(http.Hijacker)
	_, writer := w.(http.ResponseWriter)

	return readerFrom || hijacker || writer || unwraps(adapter, hc)
}

// unwraps says whether the unwrap of the adapter gets through the context (it panics when it does not).
func unwraps(adapter string, hc huma.Context) bool {
	got := false

	func() {
		defer func() { _ = recover() }()

		if adapter == adapterChi {
			_, _ = humachi.Unwrap(hc)
		} else {
			_, _ = humago.Unwrap(hc)
		}

		got = true
	}()

	return got
}

// checkHead checks what the headers say about the body: the protocol, and for a 304 no message body at all.
func checkHead(t *testing.T, tt validatorCase, resp *http.Response) {
	t.Helper()

	if tt.h2 {
		assert.Equal(t, 2, resp.ProtoMajor)
	}

	if tt.wantStatus == http.StatusNotModified {
		// a 304 has no message body, so it is not chunked either: no chunk terminator follows its headers, and no
		// length of a body that is not sent (a length of the 200 would be a promise of bytes that never come)
		assert.Empty(t, resp.TransferEncoding)
		assert.Empty(t, resp.Header.Get("Content-Length"))
		assert.LessOrEqual(t, resp.ContentLength, int64(0))
	}
}

// streamBody is the callback of a stream: it writes eventBody and flushes, in the order the row says.
func streamBody(w io.Writer, flush string) {
	flusher, _ := w.(http.Flusher)

	switch flush {
	case flushPlain:
		flusher.Flush()
	case flushController:
		_ = http.NewResponseController(controlled{w: w}).Flush()
	}

	_, _ = io.WriteString(w, eventBody)

	if flush == "" {
		flusher.Flush()
	}
}

// controlled lets [http.NewResponseController] drive the body writer of a huma context, which is no
// [http.ResponseWriter]: only the flush is forwarded (the controller calls nothing else).
type controlled struct {
	http.ResponseWriter

	w io.Writer
}

// FlushError forwards to the writer when it can flush.
func (c controlled) FlushError() error {
	if f, ok := c.w.(interface{ FlushError() error }); ok {
		return f.FlushError() //nolint:wrapcheck // the writer's own error
	}

	if f, ok := c.w.(http.Flusher); ok {
		f.Flush()

		return nil
	}

	return http.ErrNotSupported
}
