package cors_test

import (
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

func TestHandler(t *testing.T) {
	t.Parallel()

	rows := sharedRows()
	// rows of the net/http form only: the Vary that other middleware wrote, as net/http carries it
	rows = append(rows, varyRows()...)

	for _, tt := range rows {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mw, err := cors.Handler(tt.opts...)
			require.NoError(t, err)

			reached := false
			rec := httptest.NewRecorder()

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
		})
	}

	_, err := cors.Handler(cors.WithAnyOrigin(), cors.WithCredentials())
	require.ErrorIs(t, err, cors.ErrCredentials)

	t.Run("a handler writing into a header slice does not reach the next request", checkNoContamination)
	t.Run("one middleware, many goroutines", checkConcurrent)
	t.Run("options star", checkOptionsStar)
}

func checkNoContamination(t *testing.T) {
	t.Parallel()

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
	t.Parallel()

	mw, err := cors.Handler(cors.WithOrigins(app, "https://other.example"))
	require.NoError(t, err)

	h := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(hVary, "Accept")
		w.WriteHeader(http.StatusOK)
	}))

	origins := []string{app, "https://other.example", evil, ""}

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
			if origin == app || origin == "https://other.example" {
				want = []string{origin}
			}

			assert.Equal(t, want, rec.Result().Header.Values(hOrigin))
			assert.Equal(t, []string{"Accept", hOriginIn}, rec.Result().Header.Values(hVary))
		})
	}

	wg.Wait()
}

func checkOptionsStar(t *testing.T) {
	t.Parallel()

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
