package cors_test

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/cors"
)

// varyRows are rows of the net/http form: the Vary lines that other middleware wrote before the response got here.
func varyRows() []row {
	granted := func(vary string) map[string][]string {
		return map[string][]string{hVary: {vary}, hOrigin: {app}}
	}
	line := func(name string, vary []string, want string) row {
		return row{
			name: name, vary: vary, opts: []cors.Option{cors.WithOrigins(app)}, method: http.MethodGet,
			req: map[string]string{hOriginIn: app}, status: 200, reached: true, want: granted(want),
		}
	}

	return []row{
		line("vary merged with an existing line", []string{"Accept-Encoding"}, "Accept-Encoding, Origin"),
		line("vary already has origin", []string{"accept-encoding,  ORIGIN"}, "accept-encoding,  ORIGIN"),
		line("vary has origin on a later line", []string{"Accept", "Origin"}, "Accept, Origin"),
		line("vary star", []string{"*"}, "*"),
		line("vary other fields", []string{"Accept-Origin, X"}, "Accept-Origin, X, Origin"),
	}
}

// check sends the row through the net/http form and checks the answer.
func (tt row) checkHandler(t *testing.T) {
	t.Helper()

	mw, err := cors.Handler(tt.opts...)
	require.NoError(t, err)

	reached := false
	rec := httptest.NewRecorder()
	maps.Copy(rec.Header(), tt.before)

	if tt.vary != nil {
		rec.Header()[hVary] = tt.vary
	}

	mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached = true

		if tt.plain != nil {
			tt.plain(w)

			return
		}

		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(rec, tt.request())

	assert.Equal(t, tt.status, rec.Code)
	assert.Equal(t, tt.want, relevantNormalized(rec.Header()))
	assert.Equal(t, tt.reached, reached)
	assert.Equal(t, tt.body, rec.Body.String())
}

func TestHandler(t *testing.T) {
	t.Parallel()

	type testCase struct {
		run  func(t *testing.T)
		name string
	}

	// the rows of the net/http form only (the Vary that other middleware wrote, as net/http carries it) come after the
	// shared rows, then the cases that need a sequence of requests or a check of their own
	rows := append(sharedRows(), varyRows()...)
	tests := make([]testCase, 0, len(rows)+4)

	for _, tt := range rows {
		if tt.hidden {
			continue // a huma context that hides its header map: the huma form only
		}

		tests = append(tests, testCase{name: tt.name, run: tt.checkHandler})
	}

	tests = append(
		tests,
		testCase{name: "credentials with any origin", run: checkCredentialsConflict},
		testCase{
			name: "a handler writing into a header slice does not reach the next request",
			run:  checkNoContamination,
		},
		testCase{name: "one middleware, many goroutines", run: checkConcurrent},
		testCase{name: "options star", run: checkOptionsStar},
	)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			tt.run(t)
		})
	}
}

func checkCredentialsConflict(t *testing.T) {
	t.Helper()

	_, err := cors.Handler(cors.WithAnyOrigin(), cors.WithCredentials())
	require.ErrorIs(t, err, cors.ErrCredentials)
}

func checkNoContamination(t *testing.T) {
	t.Helper()

	mw, err := cors.Handler(cors.WithOrigins(app), cors.WithCredentials(), cors.WithExposeHeaders("ETag"))
	require.NoError(t, err)

	h := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hdr := w.Header()

		w.WriteHeader(http.StatusOK)

		// in place, as a handler or a later middleware could, after and before the headers were sent
		for _, name := range []string{hOrigin, hVary, hCreds, hExpose} {
			for i := range hdr[name] {
				hdr[name][i] = "https://evil.example"
			}
		}
	}))

	for range 3 {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, newRequest(get, map[string]string{hOriginIn: app}))
		assert.Equal(t, []string{app}, rec.Result().Header.Values(hOrigin))
		assert.Equal(t, []string{hOriginIn}, rec.Result().Header.Values(hVary))
		assert.Equal(t, []string{trueText}, rec.Result().Header.Values(hCreds))
		assert.Equal(t, []string{"ETag"}, rec.Result().Header.Values(hExpose))
	}
}

func checkConcurrent(t *testing.T) {
	t.Helper()

	mw, err := cors.Handler(cors.WithOrigins(app, other))
	require.NoError(t, err)

	h := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(hVary, "Accept")
		w.WriteHeader(http.StatusOK)
	}))

	origins := []string{app, other, evil, ""}

	var wg sync.WaitGroup

	for i := range 1000 {
		wg.Go(func() {
			origin := origins[i%len(origins)]
			req := map[string]string{}

			if origin != "" {
				req[hOriginIn] = origin
			}

			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, newRequest(get, req))

			want := []string(nil)
			if origin == app || origin == other {
				want = []string{origin}
			}

			assert.Equal(t, want, rec.Result().Header.Values(hOrigin))
			assert.Equal(t, []string{"Accept", hOriginIn}, rec.Result().Header.Values(hVary))
		})
	}

	wg.Wait()
}

func checkOptionsStar(t *testing.T) {
	t.Helper()

	mw, err := cors.Handler(cors.WithOrigins(app))
	require.NoError(t, err)

	req := preflightRequest()
	req.URL.Path, req.RequestURI = "*", "*"

	rec := httptest.NewRecorder()
	mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		assert.Fail(t, "a preflight never reaches the handler")
	})).ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNoContent, rec.Code)
}

func preflightRequest() *http.Request { return newRequest(options, preflight(nil)) }
