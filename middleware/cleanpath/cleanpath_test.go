package cleanpath_test

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/internal/racedetect"
	"github.com/blackbirdworks/huma-middleware/middleware/cleanpath"
)

const (
	pathEvil         = "/evil.example"
	pathEncBackslash = "/%5Cevil.com"
	pathDotInside    = "/a/./b"
	pathAB           = "/a/b"
	pathEncLead      = "/%2Fa"
	pathDouble       = "/a//b"
	pathABC          = "/a/b/c"
	pathDotDot       = "/a/../b"
	pathATrail       = "/a/"
	pathABTrail      = "/a/b/"
	pathAdmin        = "/admin"
	pathEncMid       = "/a%2Fb/c"
	pathEncDots      = "/a%2F..%2Fb"
	pathEndsDotDot   = "/a/b/.."

	wireEncBackslash = "/%5Cevil.example"
	wireEncSlashes   = "/%2f%2fevil.example"
	wireDotDotSlash  = "/a/..//evil.example"
	wireBSHost       = `/\evil.example`
	wireBSHostSlash  = `/\evil.example/`
	wireDouble       = "//evil.example"
	wireTriple       = "///evil.example"
	wireLowerBS      = "/%5cevil.example/"
	wireDotBS        = `/./\evil.example`
	wireSeenEncBS    = "/%5Cevil.example|/%5Cevil.example"
)

// seen is what the wrapped handler observed.
type seen struct {
	path, raw, escaped, requestURI string
	called                         bool
}

func run(
	t *testing.T,
	target string,
	method string,
	opts ...cleanpath.Option,
) (*httptest.ResponseRecorder, seen, *http.Request) {
	t.Helper()
	var got seen
	h := cleanpath.Handler(opts...)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = seen{r.URL.Path, r.URL.RawPath, r.URL.EscapedPath(), r.RequestURI, true}
	}))
	req := httptest.NewRequestWithContext(context.Background(), method, target, http.NoBody)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	return rec, got, req
}

func FuzzClean(f *testing.F) {
	for _, s := range []string{
		"/", "//", "/a//b", "/a/../b", "/..", "/a/%2e%2e/b", "/a%2F..%2Fb", "/a/.", "/a/b/",
		"/%2e", "/.%2E/x", "/a b", "/caf%C3%A9",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		u, err := url.ParseRequestURI(raw)
		if err != nil || u.Path == "*" || u.Opaque != "" {
			t.Skip()
		}
		for _, ts := range []cleanpath.TrailingSlash{cleanpath.KeepSlash, cleanpath.StripSlash, cleanpath.AddSlash} {
			clean := func(in *url.URL) (*url.URL, string) {
				var out *url.URL
				var requestURI string
				h := cleanpath.Handler(
					cleanpath.WithTrailingSlash(ts),
				)(
					http.HandlerFunc(
						func(_ http.ResponseWriter, r *http.Request) { out, requestURI = r.URL, r.RequestURI },
					),
				)
				req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", http.NoBody)
				c := *in
				req.URL = &c
				req.RequestURI = in.RequestURI()
				h.ServeHTTP(httptest.NewRecorder(), req)

				return out, requestURI
			}
			once, onceURI := clean(u)
			twice, _ := clean(once)
			e := once.EscapedPath()
			assert.Equal(t, e, twice.EscapedPath(), "idempotent")
			assert.Equal(t, once.Path, twice.Path)
			pathPart, _, _ := strings.Cut(onceURI, "?")
			assert.Equal(t, once.EscapedPath(), pathPart, "RequestURI is consistent with the cleaned path")
			assert.True(t, strings.HasPrefix(e, "/"))
			assert.NotContains(t, e, "//")
			lower := strings.ToLower(e)
			for seg := range strings.SplitSeq(lower, "/") {
				assert.NotContains(t, []string{".", "..", "%2e", ".%2e", "%2e.", "%2e%2e"}, seg)
			}
			rec := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", http.NoBody)
			c := *u
			req.URL = &c
			cleanpath.Handler(cleanpath.WithMode(cleanpath.Redirect), cleanpath.WithTrailingSlash(ts))(
				http.NotFoundHandler()).ServeHTTP(rec, req)
			if loc := rec.Header().Get("Location"); loc != "" {
				assertSameOrigin(t, loc)
			}
			assert.NotContains(t, e+"/", "/./")
			assert.NotContains(t, e+"/", "/../")
		}
	})
}

// FuzzRedirect drives the real handler with arbitrary request targets, the way a server hands them over: a Location
// never leaves the origin (net/url and the WHATWG reference agree), the next handler never sees a raw backslash in the
// request target, cleaning is idempotent, a clean path is never redirected, and nothing panics.
func FuzzRedirect(f *testing.F) {
	for _, s := range []string{
		wireBSHost, wireBSHostSlash, `/\/evil.example`, wireEncBackslash, wireLowerBS, wireDouble,
		wireTriple, "/%2Fevil.example", wireEncSlashes, "/.//evil.example", wireDotBS,
		wireDotDotSlash, `/a/../\evil.example`, `/\\evil.example`, `/\t/evil.example`, "/%09/evil.example",
		"/@evil.example", "/evil.example%2F..", `/\evil.example?next=//evil.example`, pathAB, pathABTrail, "/a//b?x=%2F",
		"http://evil.example/a/../b",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		u, err := url.ParseRequestURI(raw)
		if err != nil || u.Path == "*" || u.Opaque != "" {
			t.Skip()
		}
		for _, ts := range []cleanpath.TrailingSlash{cleanpath.KeepSlash, cleanpath.StripSlash, cleanpath.AddSlash} {
			once := cleanpath.Clean(u.EscapedPath(), ts)
			assert.Equal(t, once, cleanpath.Clean(once, ts), "idempotent")
			for _, mode := range []cleanpath.Mode{cleanpath.Redirect, cleanpath.Rewrite, cleanpath.Reject} {
				checkRedirectProperty(t, raw, u, mode, ts)
			}
		}
	})
}

// checkRedirectProperty runs the handler for one target and checks what FuzzRedirect promises.
func checkRedirectProperty(
	t *testing.T, raw string, u *url.URL, mode cleanpath.Mode, ts cleanpath.TrailingSlash,
) {
	t.Helper()
	var seenURI string
	called := false
	h := cleanpath.Handler(cleanpath.WithMode(mode), cleanpath.WithTrailingSlash(ts))(
		http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { called, seenURI = true, r.RequestURI }))
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", http.NoBody)
	c := *u
	req.URL, req.RequestURI = &c, raw
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if loc := rec.Header().Get("Location"); loc != "" {
		assert.True(t, staysOnOrigin(t, loc), loc)
		assert.False(t, called)
	}
	if called {
		pathPart, _, _ := strings.Cut(seenURI, "?")
		assert.NotContains(t, pathPart, `\`, "the next handler sees no raw backslash")
	}
	if p := u.EscapedPath(); cleanpath.Clean(p, ts) == p && !strings.Contains(raw, `\`) {
		assert.True(t, called, "a clean path is never redirected, rewritten or rejected")
	}
}

// TestHandler covers cleaning, the real routers behind it and what the rewritten copy gives back.
func TestHandler(t *testing.T) {
	t.Parallel()

	tests := []struct {
		run  func(t *testing.T)
		name string
	}{
		{name: "rewrite", run: runRewriteKeepSlash},
		{name: "empty and relative", run: runEmptyAndRelativePaths},
		{name: "real routers", run: runInFrontOfRealRouters},
		{name: "over the wire", run: runOverTheWire},
		{name: "raw backslash target", run: runRawBackslashTarget},
		{name: "multipart and pattern given back", run: runRewriteGivesBackWhatItsCopyLearned},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.run(t)
		})
	}
}

func runRewriteKeepSlash(t *testing.T) {
	t.Helper()

	tests := []struct {
		name        string
		target      string
		wantEscaped string
		wantPath    string
		wantRaw     string
	}{
		{name: "clean", target: pathAB, wantEscaped: pathAB, wantPath: pathAB},
		{
			name:        "scheme-relative host",
			target:      wireDouble,
			wantEscaped: pathEvil,
			wantPath:    pathEvil,
		},
		{
			name:        "three slashes host",
			target:      "///evil.example/x",
			wantEscaped: "/evil.example/x",
			wantPath:    "/evil.example/x",
		},
		{
			name:        "dotdot then double slash",
			target:      wireDotDotSlash,
			wantEscaped: pathEvil,
			wantPath:    pathEvil,
		},
		{name: "slash", target: "/", wantEscaped: "/", wantPath: "/"},
		{
			name:        "leading double slash",
			target:      pathEncLead,
			wantEscaped: pathEncLead,
			wantPath:    "//a",
			wantRaw:     pathEncLead,
		},
		{name: "double slash", target: pathDouble, wantEscaped: pathAB, wantPath: pathAB},
		{name: "many slashes", target: "/a////b///c", wantEscaped: pathABC, wantPath: pathABC},
		{name: "dot", target: "/./a", wantEscaped: "/a", wantPath: "/a"},
		{name: "dot middle", target: pathDotInside, wantEscaped: pathAB, wantPath: pathAB},
		{name: "dotdot", target: pathDotDot, wantEscaped: "/b", wantPath: "/b"},
		{name: "dotdot above root", target: "/..", wantEscaped: "/", wantPath: "/"},
		{name: "dotdot many above root", target: "/../../a", wantEscaped: "/a", wantPath: "/a"},
		{name: "trailing slash kept", target: pathATrail, wantEscaped: pathATrail, wantPath: pathATrail},
		{name: "trailing slash after clean", target: "/a//b/", wantEscaped: pathABTrail, wantPath: pathABTrail},
		{name: "trailing dotdot has no slash", target: pathEndsDotDot, wantEscaped: "/a", wantPath: "/a"},
		{name: "trailing dot has no slash", target: "/a/.", wantEscaped: "/a", wantPath: "/a"},
		{name: "dotdot then slash", target: "/a/b/../", wantEscaped: pathATrail, wantPath: pathATrail},
		{name: "admin bypass", target: "/public/../admin", wantEscaped: pathAdmin, wantPath: pathAdmin},
		{name: "encoded dots", target: "/a/%2e%2e/b", wantEscaped: "/b", wantPath: "/b"},
		{name: "encoded dots upper", target: "/a/%2E%2E/b", wantEscaped: "/b", wantPath: "/b"},
		{name: "encoded half dots", target: "/a/.%2e/b/%2e./c", wantEscaped: "/c", wantPath: "/c"},
		{name: "encoded dot", target: "/a/%2e/b", wantEscaped: pathAB, wantPath: pathAB},
		{
			name:        "encoded slash stays",
			target:      "/a%2Fb//c",
			wantEscaped: pathEncMid,
			wantPath:    pathABC,
			wantRaw:     pathEncMid,
		},
		{
			name:        "encoded slash dotdot not separator",
			target:      pathEncDots,
			wantEscaped: pathEncDots,
			wantPath:    pathDotDot,
			wantRaw:     pathEncDots,
		},
		{name: "encoded chars kept", target: "/caf%C3%A9//x", wantEscaped: "/caf%C3%A9/x", wantPath: "/café/x"},
		{name: "query preserved", target: "/a//b?x=1&y=%2F", wantEscaped: pathAB, wantPath: pathAB},
		{
			name:        "long",
			target:      "/" + strings.Repeat("a//", 2000),
			wantEscaped: "/" + strings.Repeat("a/", 1999) + "a/",
			wantPath:    "/" + strings.Repeat("a/", 1999) + "a/",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec, got, req := run(t, tt.target, http.MethodGet)
			require.True(t, got.called)
			assert.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, tt.wantEscaped, got.escaped)
			assert.Equal(t, tt.wantPath, got.path)
			assert.Equal(t, tt.wantRaw, got.raw)
			wantURI := tt.wantEscaped
			if _, query, found := strings.Cut(tt.target, "?"); found {
				wantURI += "?" + query
			}
			assert.Equal(t, wantURI, got.requestURI, "RequestURI is the cleaned escaped path and the original query")
			assert.Equal(t, tt.target, req.RequestURI, "the caller's RequestURI is not mutated")
			orig, err := url.ParseRequestURI(tt.target)
			require.NoError(t, err)
			assert.Equal(t, orig.Path, req.URL.Path, "the caller's request is not mutated")
			assert.Equal(t, orig.RawPath, req.URL.RawPath)
		})
	}
}

func runEmptyAndRelativePaths(t *testing.T) {
	t.Helper()

	tests := []struct {
		name string
		want string
		url  url.URL
	}{
		{name: "empty", url: url.URL{}, want: "/"},
		{name: "relative", url: url.URL{Path: "a/b"}, want: pathAB},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var got string
			h := cleanpath.Handler()(
				http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.URL.Path }),
			)
			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", http.NoBody)
			u := tt.url
			req.URL = &u
			h.ServeHTTP(httptest.NewRecorder(), req)
			assert.Equal(t, tt.want, got)
		})
	}
}

func runInFrontOfRealRouters(t *testing.T) {
	t.Helper()

	type out struct {
		Body struct {
			Who string `json:"who"`
		}
	}
	build := map[string]func() http.Handler{
		"servemux+huma": func() http.Handler {
			mux := http.NewServeMux()
			api := humago.New(mux, huma.DefaultConfig("t", "1"))
			huma.Get(api, "/public", func(context.Context, *struct{}) (*out, error) { return &out{}, nil })
			huma.Get(api, pathAdmin, func(context.Context, *struct{}) (*out, error) {
				o := &out{}
				o.Body.Who = "admin"

				return o, nil
			})

			return mux
		},
		"chi": func() http.Handler {
			r := chi.NewRouter()
			r.Get(pathAdmin, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"who":"admin"}`)) })

			return r
		},
	}
	for name, mk := range build {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := cleanpath.Handler()(mk())
			for _, target := range []string{pathAdmin, "/public/../admin", "//admin", "/./admin", "/x/%2e%2e/admin"} {
				rec := httptest.NewRecorder()
				h.ServeHTTP(
					rec,
					httptest.NewRequestWithContext(context.Background(), http.MethodGet, target, http.NoBody),
				)
				assert.Equal(t, http.StatusOK, rec.Code, target)
				assert.Contains(t, rec.Body.String(), "admin", target)
			}
		})
	}
}

// runRewriteGivesBackWhatItsCopyLearned checks the multipart form (whose temporary files net/http removes
// through the original request) and the routing pattern (read by the wrappers around).
func runRewriteGivesBackWhatItsCopyLearned(t *testing.T) {
	t.Helper()

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", "a.txt")
	require.NoError(t, err)
	_, err = fw.Write([]byte("hello"))
	require.NoError(t, err)
	require.NoError(t, mw.Close())

	var seen *http.Request
	mux := http.NewServeMux()
	mux.HandleFunc("POST /upload/{id}", func(w http.ResponseWriter, r *http.Request) {
		seen = r
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		assert.NoError(t, r.ParseMultipartForm(1)) //nolint:gosec // G120: the test body is a few bytes
	})
	h := cleanpath.Handler()(mux)
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "//upload//7", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	h.ServeHTTP(httptest.NewRecorder(), req)
	t.Cleanup(func() { // the handler is called directly, so the server that removes the upload files is not there
		if req.MultipartForm != nil {
			assert.NoError(t, req.MultipartForm.RemoveAll())
		}
	})

	require.NotNil(t, seen)
	require.NotNil(t, req.MultipartForm, "the original request holds the form, so the server removes its files")
	assert.Same(t, seen.MultipartForm, req.MultipartForm)
	assert.Equal(t, "POST /upload/{id}", req.Pattern)
	assert.Equal(t, "//upload//7", req.RequestURI, "the original request is otherwise untouched")
}

// TestWithMode covers the redirect and reject modes.
func TestWithMode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		run  func(t *testing.T)
		name string
	}{
		{name: "redirect", run: runRedirect},
		{name: "reject", run: runReject},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.run(t)
		})
	}
}

// redirectCase is a request to the Redirect mode and what it must answer.
type redirectCase struct {
	name         string
	method       string
	target       string
	wantLocation string
	wantCode     int
	wantCalled   bool
}

// redirectCases are the cases of the Redirect mode.
func redirectCases() []redirectCase {
	return []redirectCase{
		{
			name:         "get",
			method:       http.MethodGet,
			target:       pathDouble,
			wantCode:     http.StatusMovedPermanently,
			wantLocation: pathAB,
		},
		{
			name:         "head",
			method:       http.MethodHead,
			target:       pathDotDot,
			wantCode:     http.StatusMovedPermanently,
			wantLocation: "/b",
		},
		{
			name:         "post",
			method:       http.MethodPost,
			target:       pathDouble,
			wantCode:     http.StatusPermanentRedirect,
			wantLocation: pathAB,
		},
		{
			name:         "delete",
			method:       http.MethodDelete,
			target:       pathDotInside,
			wantCode:     http.StatusPermanentRedirect,
			wantLocation: pathAB,
		},
		{
			name:         "query kept",
			method:       http.MethodGet,
			target:       "/a//b?x=1&y=%2F",
			wantCode:     http.StatusMovedPermanently,
			wantLocation: "/a/b?x=1&y=%2F",
		},
		{
			name:         "empty query kept",
			method:       http.MethodGet,
			target:       "/a//b?",
			wantCode:     http.StatusMovedPermanently,
			wantLocation: "/a/b?",
		},
		{
			name:         "encoded slash kept",
			method:       http.MethodGet,
			target:       "/a%2Fb//c",
			wantCode:     http.StatusMovedPermanently,
			wantLocation: pathEncMid,
		},
		{
			name:         "no open redirect",
			method:       http.MethodGet,
			target:       "//evil.com//x",
			wantCode:     http.StatusMovedPermanently,
			wantLocation: "/evil.com/x",
		},
		{
			name:         "backslash stays encoded",
			method:       http.MethodGet,
			target:       "/%5Cevil.com//x",
			wantCode:     http.StatusMovedPermanently,
			wantLocation: "/%5Cevil.com/x",
		},
		{name: "clean passes", method: http.MethodGet, target: pathAB, wantCode: http.StatusOK, wantCalled: true},
	}
}

// openRedirectCases are attempts at an open redirect: whatever the path, the Location is a same-origin path.
func openRedirectCases() []redirectCase {
	return []redirectCase{
		{
			name:         "scheme-relative host",
			method:       http.MethodGet,
			target:       wireDouble,
			wantCode:     http.StatusMovedPermanently,
			wantLocation: pathEvil,
		},
		{
			name:         "backslash host",
			method:       http.MethodGet,
			target:       "/\\evil.example",
			wantCode:     http.StatusMovedPermanently,
			wantLocation: wireEncBackslash,
		},
		{
			name:         "encoded backslash host",
			method:       http.MethodGet,
			target:       "/%5Cevil.example//x",
			wantCode:     http.StatusMovedPermanently,
			wantLocation: "/%5Cevil.example/x",
		},
		{
			name:         "encoded slashes host",
			method:       http.MethodGet,
			target:       "/%2F%2Fevil.example//x",
			wantCode:     http.StatusMovedPermanently,
			wantLocation: "/%2F%2Fevil.example/x",
		},
		{
			name:         "three slashes host",
			method:       http.MethodGet,
			target:       wireTriple,
			wantCode:     http.StatusMovedPermanently,
			wantLocation: pathEvil,
		},
		{
			name:         "dot then backslash",
			method:       http.MethodGet,
			target:       "/./\\evil.example",
			wantCode:     http.StatusMovedPermanently,
			wantLocation: wireEncBackslash,
		},
		{
			name:         "dotdot then double slash",
			method:       http.MethodGet,
			target:       wireDotDotSlash,
			wantCode:     http.StatusMovedPermanently,
			wantLocation: pathEvil,
		},
		{
			name:         "tab between slashes",
			method:       http.MethodGet,
			target:       "/%09/evil.example//x",
			wantCode:     http.StatusMovedPermanently,
			wantLocation: "/%09/evil.example/x",
		},
		{
			name:         "host with query",
			method:       http.MethodGet,
			target:       "//evil.example?next=//other",
			wantCode:     http.StatusMovedPermanently,
			wantLocation: "/evil.example?next=//other",
		},
		{
			name:         "backslash host with query",
			method:       http.MethodGet,
			target:       "/\\evil.example?x=1",
			wantCode:     http.StatusMovedPermanently,
			wantLocation: "/%5Cevil.example?x=1",
		},
	}
}

func runRedirect(t *testing.T) {
	t.Helper()

	tests := append(redirectCases(), openRedirectCases()...)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec, got, _ := run(t, tt.target, tt.method, cleanpath.WithMode(cleanpath.Redirect))
			assert.Equal(t, tt.wantCode, rec.Code)
			loc := rec.Header().Get("Location")
			assert.Equal(t, tt.wantLocation, loc)
			assert.Equal(t, tt.wantCalled, got.called)
			if loc != "" {
				assertSameOrigin(t, loc)
			}
		})
	}
}

func runReject(t *testing.T) {
	t.Helper()

	custom := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadRequest) })
	tests := []struct {
		name       string
		target     string
		opts       []cleanpath.Option
		wantCode   int
		wantCalled bool
	}{
		{
			name:     "default 404",
			opts:     []cleanpath.Option{cleanpath.WithMode(cleanpath.Reject)},
			target:   pathDouble,
			wantCode: http.StatusNotFound,
		},
		{
			name:     "custom handler",
			opts:     []cleanpath.Option{cleanpath.WithMode(cleanpath.Reject), cleanpath.WithRejectHandler(custom)},
			target:   pathDotDot,
			wantCode: http.StatusBadRequest,
		},
		{
			name: "clean passes", opts: []cleanpath.Option{cleanpath.WithMode(cleanpath.Reject)},
			target: pathAB, wantCode: http.StatusOK, wantCalled: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec, got, _ := run(t, tt.target, http.MethodGet, tt.opts...)
			assert.Equal(t, tt.wantCode, rec.Code)
			assert.Equal(t, tt.wantCalled, got.called)
		})
	}
}

// TestWithTrailingSlash covers the trailing slash policies.
func TestWithTrailingSlash(t *testing.T) {
	t.Parallel()

	tests := []struct {
		run  func(t *testing.T)
		name string
	}{
		{name: "policies", run: runTrailingSlashPolicy},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.run(t)
		})
	}
}

func runTrailingSlashPolicy(t *testing.T) {
	t.Helper()

	tests := []struct {
		name   string
		target string
		want   string
		policy cleanpath.TrailingSlash
	}{
		{name: "keep with", policy: cleanpath.KeepSlash, target: pathATrail, want: pathATrail},
		{name: "keep without", policy: cleanpath.KeepSlash, target: "/a", want: "/a"},
		{name: "strip with", policy: cleanpath.StripSlash, target: pathATrail, want: "/a"},
		{name: "strip without", policy: cleanpath.StripSlash, target: "/a", want: "/a"},
		{name: "strip nested", policy: cleanpath.StripSlash, target: "/a//b/", want: pathAB},
		{name: "strip root", policy: cleanpath.StripSlash, target: "/", want: "/"},
		{name: "strip root doubled", policy: cleanpath.StripSlash, target: "//", want: "/"},
		{name: "add without", policy: cleanpath.AddSlash, target: "/a", want: pathATrail},
		{name: "add with", policy: cleanpath.AddSlash, target: pathATrail, want: pathATrail},
		{name: "add root", policy: cleanpath.AddSlash, target: "/", want: "/"},
		{name: "add after dotdot", policy: cleanpath.AddSlash, target: pathEndsDotDot, want: pathATrail},
		{name: "add to root dotdot", policy: cleanpath.AddSlash, target: "/a/..", want: "/"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, got, _ := run(t, tt.target, http.MethodGet, cleanpath.WithTrailingSlash(tt.policy))
			assert.Equal(t, tt.want, got.escaped)
		})
	}
}

// TestWithSkip covers the requests that are left alone.
func TestWithSkip(t *testing.T) {
	t.Parallel()

	tests := []struct {
		run  func(t *testing.T)
		name string
	}{
		{name: "skips", run: runSkips},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.run(t)
		})
	}
}

func runSkips(t *testing.T) {
	t.Helper()

	tests := []struct {
		name   string
		method string
		target string
		opaque string
		want   string
		opts   []cleanpath.Option
	}{
		{name: "connect", method: http.MethodConnect, target: pathDouble, want: pathDouble},
		{name: "options star", method: http.MethodOptions, target: "*", want: "*"},
		{name: "opaque url", method: http.MethodGet, target: "", opaque: "0", want: ""},
		{
			name:   "predicate",
			method: http.MethodGet,
			target: "/skip//me",
			opts: []cleanpath.Option{
				cleanpath.WithSkip(func(r *http.Request) bool { return strings.HasPrefix(r.URL.Path, "/skip") }),
			},
			want: "/skip//me",
		},
		{
			name: "predicate false", method: http.MethodGet, target: "/other//me",
			opts: []cleanpath.Option{cleanpath.WithSkip(func(*http.Request) bool { return false })},
			want: "/other/me",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var got string
			h := cleanpath.Handler(
				tt.opts...)(
				http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.URL.Path }),
			)
			req := httptest.NewRequestWithContext(context.Background(), tt.method, "/", http.NoBody)
			req.URL = &url.URL{Path: tt.target, Opaque: tt.opaque}
			h.ServeHTTP(httptest.NewRecorder(), req)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestAllocs pins what the middleware allocates.
func TestAllocs(t *testing.T) { //nolint:paralleltest // AllocsPerRun panics in parallel tests
	tests := []struct {
		run  func(t *testing.T)
		name string
	}{
		{name: "clean paths", run: runNoAllocationsOnCleanPaths},
		{name: "rewrite", run: runRewriteAllocations},
	}
	for _, tt := range tests { //nolint:paralleltest // AllocsPerRun panics in parallel tests
		t.Run(tt.name, tt.run)
	}
}

// runNoAllocationsOnCleanPaths is sequential on purpose: [testing.AllocsPerRun] panics in parallel tests and
// would count the allocations of other goroutines.
func runNoAllocationsOnCleanPaths(t *testing.T) {
	t.Helper()
	if racedetect.Enabled {
		t.Skip("allocation counts mean nothing under the race detector; see task allocs")
	}
	tests := []struct {
		name       string
		target     string
		opts       []cleanpath.Option
		wantAllocs float64
	}{
		{name: "plain", target: pathABC},
		{name: "slash", target: "/"},
		{name: "trailing", target: pathABTrail},
		{name: "encoded", target: "/caf%C3%A9/a%2Fb"},
		{name: "strip", target: pathAB, opts: []cleanpath.Option{cleanpath.WithTrailingSlash(cleanpath.StripSlash)}},
		{name: "add", target: pathABTrail, opts: []cleanpath.Option{cleanpath.WithTrailingSlash(cleanpath.AddSlash)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := cleanpath.Handler(tt.opts...)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, tt.target, http.NoBody)
			rec := httptest.NewRecorder()
			assert.InDelta(t, tt.wantAllocs, testing.AllocsPerRun(100, func() { h.ServeHTTP(rec, req) }), 0)
		})
	}
}

// runRewriteAllocations pins the cost of a rewrite: the request with its URL (one object) and the cleaned path.
// It is sequential: [testing.AllocsPerRun] panics in parallel tests.
func runRewriteAllocations(t *testing.T) {
	t.Helper()
	if racedetect.Enabled {
		t.Skip("allocation counts mean nothing under the race detector; see task allocs")
	}
	tests := []struct {
		name   string
		target string
		want   float64
	}{
		{name: "double slash", target: "//a/b", want: 2},
		{name: "dot segment", target: pathDotInside, want: 2},
		{name: "dotdot", target: "/a/../b", want: 2},
		{name: "with a query", target: "//a/b?x=1", want: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := cleanpath.Handler()(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, tt.target, http.NoBody)
			rec := httptest.NewRecorder()
			assert.InDelta(t, tt.want, testing.AllocsPerRun(100, func() { h.ServeHTTP(rec, req) }), 0)
		})
	}
}

// TestWithRejectHandler covers the handler that answers a rejected request.
func TestWithRejectHandler(t *testing.T) {
	t.Parallel()

	teapot := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	rejecting := []cleanpath.Option{cleanpath.WithMode(cleanpath.Reject), cleanpath.WithRejectHandler(teapot)}
	tests := []struct {
		name       string
		target     string
		opts       []cleanpath.Option
		wantStatus int
	}{
		{name: "custom handler", opts: rejecting, target: pathDouble, wantStatus: http.StatusTeapot},
		{name: "clean path passes", opts: rejecting, target: "/a/b", wantStatus: http.StatusOK},
		{
			name: "unused when rewriting", opts: []cleanpath.Option{cleanpath.WithRejectHandler(teapot)},
			target: pathDouble, wantStatus: http.StatusOK,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec, _, _ := run(t, tt.target, http.MethodGet, tt.opts...)
			assert.Equal(t, tt.wantStatus, rec.Code)
		})
	}
}

// assertSameOrigin checks that a redirect target is an absolute path on the same host: it parses without a host and
// does not start with two slashes or a slash and a backslash, which a browser reads as another host.
func assertSameOrigin(t *testing.T, loc string) {
	t.Helper()
	loc, _, _ = strings.Cut(loc, "?") // the query is the client's, and may hold anything
	u, err := url.Parse(loc)
	require.NoError(t, err)
	assert.Empty(t, u.Host)
	assert.Empty(t, u.Scheme)
	assert.True(t, strings.HasPrefix(loc, "/"))
	assert.False(t, strings.HasPrefix(loc, "//"))
	assert.False(t, strings.HasPrefix(loc, "/\\"))
	assert.NotContains(t, loc[:min(len(loc), 3)], "\t")
}

// TestClean covers the exported clean function: the rules the middleware applies to an escaped path.
func TestClean(t *testing.T) {
	t.Parallel()

	const (
		keep, strip, add = cleanpath.KeepSlash, cleanpath.StripSlash, cleanpath.AddSlash
		encodedSlash     = "/a%2fb/c"
	)
	tests := []struct {
		name  string
		in    string
		want  string
		slash cleanpath.TrailingSlash
		// viaMiddleware: the middleware, given the URL of this path, cleans it to the same result.
		viaMiddleware bool
	}{
		{name: "already clean", in: pathABC, want: pathABC, slash: keep},
		{name: "slash only", in: "/", want: "/", slash: strip},
		{name: "slash only add", in: "/", want: "/", slash: add},
		{name: "dot segment", in: pathDotInside, want: pathAB, slash: keep},
		{name: "dotdot segment", in: "/a/b/../c", want: "/a/c", slash: keep},
		{name: "dotdot above root", in: "/../../a", want: "/a", slash: keep},
		{name: "ends in dotdot", in: pathEndsDotDot, want: "/a", slash: keep},
		{name: "ends in dotdot add", in: pathEndsDotDot, want: "/a/", slash: add},
		{name: "ends in dot", in: "/a/b/.", want: pathAB, slash: keep},
		{name: "dotdot to root", in: "/a/..", want: "/", slash: keep},
		{name: "doubled slashes", in: "//a///b", want: pathAB, slash: keep},
		{name: "trailing slash kept", in: pathABTrail, want: pathABTrail, slash: keep},
		{name: "trailing slash stripped", in: pathABTrail, want: pathAB, slash: strip},
		{name: "trailing slash added", in: pathAB, want: pathABTrail, slash: add},
		{name: "doubled trailing slash", in: "/a/b//", want: pathABTrail, slash: keep},
		{name: "encoded dot lower", in: "/a/%2e/b", want: pathAB, slash: keep},
		{name: "encoded dot upper", in: "/a/%2E/b", want: pathAB, slash: keep},
		{name: "encoded dotdot lower", in: "/a/x/%2e%2e/b", want: pathAB, slash: keep},
		{name: "encoded dotdot upper", in: "/a/x/%2E%2E/b", want: pathAB, slash: keep},
		{name: "mixed dotdot", in: "/a/x/.%2e/b", want: pathAB, slash: keep},
		{name: "mixed dotdot reversed", in: "/a/x/%2E./b", want: pathAB, slash: keep},
		{name: "encoded dots over a guard", in: "/public/%2e%2e/admin", want: pathAdmin, slash: keep},
		{name: "encoded slash is data", in: encodedSlash, want: encodedSlash, slash: keep},
		{name: "upper encoded slash is data", in: "/a%2Fb/c", want: "/a%2Fb/c", slash: keep},
		{name: "encoded slash segment", in: "/a/%2f/../b", want: pathAB, slash: keep},
		{name: "encoded slash with dots", in: pathEncDots, want: pathEncDots, slash: keep},
		{name: "other escapes kept", in: "/a%20b/./c", want: "/a%20b/c", slash: keep},
		{name: "slash backslash", in: `/\evil.com`, want: pathEncBackslash, slash: keep, viaMiddleware: true},
		{name: "slash two backslashes", in: `/\\evil.com`, want: "/%5C%5Cevil.com", slash: keep, viaMiddleware: true},
		{name: "backslash inside", in: `/a/b\c/d\`, want: "/a/b%5Cc/d%5C", slash: keep, viaMiddleware: true},
		{name: "backslash with dots", in: `/a/..\x/../\y`, want: "/a/%5Cy", slash: keep},
		{name: "double slash host", in: "//evil.com", want: "/evil.com", slash: keep, viaMiddleware: true},
		{name: "triple slash", in: "///evil.com", want: "/evil.com", slash: strip, viaMiddleware: true},
		{name: "encoded backslash upper", in: pathEncBackslash, want: pathEncBackslash, slash: keep},
		{name: "encoded backslash lower", in: "/%5cevil.com", want: "/%5cevil.com", slash: keep},
		{name: "empty path", in: "", want: "/", slash: keep},
		{name: "no leading slash", in: "a/b", want: pathAB, slash: keep},
		{name: "non-ascii raw", in: "/caf\u00e9/../x", want: "/x", slash: keep},
		{name: "non-ascii raw kept", in: "/\u00e9//\u00fc", want: "/\u00e9/\u00fc", slash: keep},
		{name: "non-ascii escaped", in: "/%C3%A9/./y", want: "/%C3%A9/y", slash: keep},
		{
			name:  "long path",
			in:    "/" + strings.Repeat("seg/", 100) + "../end",
			want:  "/" + strings.Repeat("seg/", 99) + "end",
			slash: keep,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := cleanpath.Clean(tt.in, tt.slash)
			assert.Equal(t, tt.want, got)
			assert.False(t, strings.HasPrefix(got, "//"), "never scheme-relative")
			assert.False(t, strings.HasPrefix(got, `/\`), "never scheme-relative")
			if unescaped, err := url.PathUnescape(tt.in); err == nil && strings.HasPrefix(tt.in, "/") {
				// The function and the middleware agree on what the middleware accepts: the escaped path of a URL.
				u := &url.URL{Path: unescaped, RawPath: tt.in}
				served := ""
				h := cleanpath.Handler(cleanpath.WithTrailingSlash(tt.slash))(
					http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { served = r.URL.EscapedPath() }),
				)
				req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", http.NoBody)
				req.URL = u
				h.ServeHTTP(httptest.NewRecorder(), req)
				assert.Equal(t, cleanpath.Clean(u.EscapedPath(), tt.slash), served)
				if tt.viaMiddleware {
					assert.Equal(t, served, got, "the same as the middleware")
				}
			}
		})
	}
}

// wireResult is what a client that does not follow redirects sees, and what the next handler saw.
type wireResult struct {
	location string // the Location header
	seen     string // escaped path and request target the next handler saw, "" when it was not called
	status   int
}

// overTheWire writes the request target to a real server as it is, so that no client normalises it, and reads the
// answer. The handler is the middleware in front of a handler that records what it was given.
func overTheWire(t *testing.T, target string, front func(http.Handler) http.Handler) wireResult {
	t.Helper()
	var seen string
	srv := httptest.NewServer(front(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.URL.EscapedPath() + "|" + r.RequestURI
		w.WriteHeader(http.StatusNoContent)
	})))
	t.Cleanup(srv.Close)

	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", srv.Listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, conn.Close()) })
	_, err = fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: good.example\r\nConnection: close\r\n\r\n", target)
	require.NoError(t, err)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	return wireResult{status: resp.StatusCode, location: resp.Header.Get("Location"), seen: seen}
}

// staysOnOrigin is a small WHATWG URL reference: a Location resolved against "http://good.example/" keeps the host
// "good.example" only when, after the parser dropped tabs and newlines, it is a path whose second character is neither
// a slash nor a backslash. A Location of another form is never written by this package, so it counts as leaving.
func staysOnOrigin(t *testing.T, loc string) bool {
	t.Helper()
	dropped := strings.NewReplacer("\t", "", "\r", "", "\n", "").Replace(loc)
	if dropped == "" || dropped[0] != '/' || (len(dropped) > 1 && (dropped[1] == '/' || dropped[1] == '\\')) {
		return false
	}
	base, err := url.Parse("http://good.example/")
	require.NoError(t, err)
	// The query and the fragment are the client's own bytes and decide nothing about the host.
	head, _, _ := strings.Cut(loc, "?")
	head, _, _ = strings.Cut(head, "#")
	got, err := base.Parse(head)
	if err != nil {
		return false
	}

	return got.Host == "good.example"
}

// wireCase is a request target, the mode and policy it is sent to, and what the client and the next handler saw.
type wireCase struct {
	name   string
	target string
	want   wireResult
	mode   cleanpath.Mode
	slash  cleanpath.TrailingSlash
}

// wireCases are the request targets of an open redirect attempt, in every mode.
func wireCases() []wireCase {
	const (
		keep, strip, add          = cleanpath.KeepSlash, cleanpath.StripSlash, cleanpath.AddSlash
		redirect, rewrite, reject = cleanpath.Redirect, cleanpath.Rewrite, cleanpath.Reject
		moved                     = http.StatusMovedPermanently
		served                    = http.StatusNoContent
	)

	return []wireCase{
		{name: "redirect backslash host", target: wireBSHost, mode: redirect, slash: keep,
			want: wireResult{status: moved, location: wireEncBackslash}},
		{name: "redirect backslash host slash", target: wireBSHostSlash, mode: redirect, slash: keep,
			want: wireResult{status: moved, location: "/%5Cevil.example/"}},
		{name: "redirect backslash host strip", target: wireBSHostSlash, mode: redirect, slash: strip,
			want: wireResult{status: moved, location: wireEncBackslash}},
		{name: "redirect backslash host add", target: wireBSHost, mode: redirect, slash: add,
			want: wireResult{status: moved, location: "/%5Cevil.example/"}},
		{name: "redirect backslash slash host", target: `/\/evil.example`, mode: redirect, slash: keep,
			want: wireResult{status: moved, location: "/%5C/evil.example"}},
		{name: "redirect two backslashes", target: `/\\evil.example`, mode: redirect, slash: keep,
			want: wireResult{status: moved, location: "/%5C%5Cevil.example"}},
		{name: "redirect backslash literal t", target: `/\t/evil.example`, mode: redirect, slash: keep,
			want: wireResult{status: moved, location: "/%5Ct/evil.example"}},
		{name: "redirect encoded backslash", target: wireEncBackslash, mode: redirect, slash: keep,
			want: wireResult{status: served, seen: wireSeenEncBS}},
		{name: "redirect encoded backslash lower", target: wireLowerBS, mode: redirect, slash: keep,
			want: wireResult{status: served, seen: "/%5cevil.example/|/%5cevil.example/"}},
		{name: "redirect encoded backslash lower strip", target: wireLowerBS, mode: redirect, slash: strip,
			want: wireResult{status: moved, location: "/%5cevil.example"}},
		{name: "redirect double slash", target: wireDouble, mode: redirect, slash: keep,
			want: wireResult{status: moved, location: pathEvil}},
		{name: "redirect triple slash", target: wireTriple, mode: redirect, slash: keep,
			want: wireResult{status: moved, location: pathEvil}},
		{name: "redirect encoded slash", target: "/%2Fevil.example", mode: redirect, slash: keep,
			want: wireResult{status: served, seen: "/%2Fevil.example|/%2Fevil.example"}},
		{name: "redirect two encoded slashes", target: wireEncSlashes, mode: redirect, slash: keep,
			want: wireResult{status: served, seen: "/%2f%2fevil.example|/%2f%2fevil.example"}},
		{name: "redirect dot double slash", target: "/.//evil.example", mode: redirect, slash: keep,
			want: wireResult{status: moved, location: pathEvil}},
		{name: "redirect dot backslash", target: wireDotBS, mode: redirect, slash: keep,
			want: wireResult{status: moved, location: wireEncBackslash}},
		{name: "redirect dotdot double slash", target: wireDotDotSlash, mode: redirect, slash: keep,
			want: wireResult{status: moved, location: pathEvil}},
		{name: "redirect dotdot backslash", target: `/a/../\evil.example`, mode: redirect, slash: keep,
			want: wireResult{status: moved, location: wireEncBackslash}},
		{name: "redirect encoded tab", target: "/%09/evil.example", mode: redirect, slash: keep,
			want: wireResult{status: served, seen: "/%09/evil.example|/%09/evil.example"}},
		{name: "redirect encoded newline", target: "/%0a/evil.example", mode: redirect, slash: keep,
			want: wireResult{status: served, seen: "/%0a/evil.example|/%0a/evil.example"}},
		{name: "redirect raw tab", target: "/\t/evil.example", mode: redirect, slash: keep,
			want: wireResult{status: http.StatusBadRequest}},
		{name: "redirect raw newline", target: "/\n/evil.example", mode: redirect, slash: keep,
			want: wireResult{status: http.StatusBadRequest}},
		{name: "redirect at sign", target: "/@evil.example", mode: redirect, slash: keep,
			want: wireResult{status: served, seen: "/@evil.example|/@evil.example"}},
		{name: "redirect encoded slash dotdot", target: "/evil.example%2F..", mode: redirect, slash: keep,
			want: wireResult{status: served, seen: "/evil.example%2F..|/evil.example%2F.."}},
		{name: "redirect absolute form", target: "http://evil.example/a/../b", mode: redirect, slash: keep,
			want: wireResult{status: moved, location: "/b"}},
		{name: "redirect query kept", target: "/a/b/..?next=//evil.example", mode: redirect, slash: keep,
			want: wireResult{status: moved, location: "/a?next=//evil.example"}},
		{name: "redirect query kept add", target: "/a//b?q=%2F%2F", mode: redirect, slash: add,
			want: wireResult{status: moved, location: "/a/b/?q=%2F%2F"}},
		{name: "redirect backslash query kept", target: `/\evil.example?next=//evil.example&x=\y`, mode: redirect,
			slash: keep, want: wireResult{status: moved, location: `/%5Cevil.example?next=//evil.example&x=\y`}},
		{name: "redirect empty query kept", target: "/a/..?", mode: redirect, slash: keep,
			want: wireResult{status: moved, location: "/?"}},
		{name: "redirect slash change only", target: pathAB, mode: redirect, slash: add,
			want: wireResult{status: moved, location: pathABTrail}},
		{name: "redirect clean", target: pathAB, mode: redirect, slash: keep,
			want: wireResult{status: served, seen: pathAB + "|" + pathAB}},
		{name: "rewrite backslash host", target: wireBSHost, mode: rewrite, slash: keep,
			want: wireResult{status: served, seen: wireSeenEncBS}},
		{name: "rewrite backslash host slash strip", target: wireBSHostSlash, mode: rewrite, slash: strip,
			want: wireResult{status: served, seen: wireSeenEncBS}},
		{name: "rewrite backslash query", target: `/\evil.example?x=\y`, mode: rewrite, slash: keep,
			want: wireResult{status: served, seen: `/%5Cevil.example|/%5Cevil.example?x=\y`}},
		{name: "rewrite double slash", target: wireDouble, mode: rewrite, slash: keep,
			want: wireResult{status: served, seen: "/evil.example|/evil.example"}},
		{name: "rewrite encoded slash", target: wireEncSlashes, mode: rewrite, slash: add,
			want: wireResult{status: served, seen: "/%2f%2fevil.example/|/%2f%2fevil.example/"}},
		{name: "reject backslash host", target: wireBSHost, mode: reject, slash: keep,
			want: wireResult{status: http.StatusNotFound}},
		{name: "reject double slash", target: wireDouble, mode: reject, slash: keep,
			want: wireResult{status: http.StatusNotFound}},
		{name: "reject encoded backslash", target: wireEncBackslash, mode: reject, slash: keep,
			want: wireResult{status: served, seen: wireSeenEncBS}},
	}
}

// runOverTheWire sends the request targets of an open redirect attempt to a real server, in every mode and for every
// trailing slash policy.
func runOverTheWire(t *testing.T) {
	t.Helper()

	tests := wireCases()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := overTheWire(
				t,
				tt.target,
				cleanpath.Handler(cleanpath.WithMode(tt.mode), cleanpath.WithTrailingSlash(tt.slash)),
			)
			assert.Equal(t, tt.want, got)
			if got.location != "" {
				assert.True(t, staysOnOrigin(t, got.location), got.location)
			}
		})
	}
}

// runRawBackslashTarget is the huma form: the middleware in front of a huma API on an [http.ServeMux]. A raw backslash
// in the request target is answered like any other unclean path, in every mode, before the router sees it.
func runRawBackslashTarget(t *testing.T) {
	t.Helper()

	type out struct {
		Body struct{ OK bool }
	}
	front := func(mode cleanpath.Mode) func(http.Handler) http.Handler {
		return func(_ http.Handler) http.Handler {
			mux := http.NewServeMux()
			api := humago.New(mux, huma.DefaultConfig("test", "1"))
			huma.Get(api, pathEvil, func(context.Context, *struct{}) (*out, error) {
				return &out{}, nil
			})

			return cleanpath.Handler(cleanpath.WithMode(mode))(mux)
		}
	}
	tests := []struct {
		name   string
		target string
		want   wireResult
		mode   cleanpath.Mode
	}{
		{name: "redirect", target: wireBSHost, mode: cleanpath.Redirect,
			want: wireResult{status: http.StatusMovedPermanently, location: wireEncBackslash}},
		{name: "redirect double slash", target: wireDouble, mode: cleanpath.Redirect,
			want: wireResult{status: http.StatusMovedPermanently, location: pathEvil}},
		{name: "rewrite double slash", target: wireDouble, mode: cleanpath.Rewrite,
			want: wireResult{status: http.StatusOK}},
		{name: "rewrite backslash", target: wireBSHost, mode: cleanpath.Rewrite,
			want: wireResult{status: http.StatusNotFound}},
		{name: "reject backslash", target: wireBSHost, mode: cleanpath.Reject,
			want: wireResult{status: http.StatusNotFound}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := overTheWire(t, tt.target, front(tt.mode))
			assert.Equal(t, tt.want, got)
		})
	}
}
