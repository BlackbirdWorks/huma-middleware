package cors_test

import (
	"net/http"
	"net/http/httptest"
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

				w.WriteHeader(http.StatusOK)
			})).ServeHTTP(rec, newRequest(tt.method, tt.req))

			assert.Equal(t, tt.status, rec.Code)
			assert.Equal(t, tt.want, relevantNormalized(rec.Header()))
			assert.Equal(t, tt.reached, reached)
			assert.Empty(t, rec.Body.Bytes())
		})
	}

	_, err := cors.Handler(cors.WithAnyOrigin(), cors.WithCredentials())
	require.ErrorIs(t, err, cors.ErrCredentials)
}
