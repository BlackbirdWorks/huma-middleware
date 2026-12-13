package middleware_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/middleware/accesslog"
	"github.com/blackbirdworks/huma-middleware/middleware/cleanpath"
	"github.com/blackbirdworks/huma-middleware/middleware/compression"
	"github.com/blackbirdworks/huma-middleware/middleware/logging"
	"github.com/blackbirdworks/huma-middleware/middleware/recovery"
	"github.com/blackbirdworks/huma-middleware/middleware/tracing"
	"github.com/blackbirdworks/huma-middleware/testhelpers/logcapture"
)

// mwList is a list of huma middleware.
type mwList = []func(huma.Context, func(huma.Context))

const (
	pathNC = "/nc"
	genID  = "gen-1"
)

// TestNewContext runs every middleware, alone and stacked, on a request whose context already carries the state of
// logging.NewContext: none panics, and the middleware that log write to the logger of that state.
func TestNewContext(t *testing.T) {
	t.Parallel()

	gen := accesslog.WithRequestIDGenerator(func() string { return genID })
	tests := []struct {
		plain      func(l *slog.Logger) func(http.Handler) http.Handler
		huma       func(t *testing.T, api huma.API, l *slog.Logger) mwList
		name       string
		panics     bool
		wantAccess bool
	}{
		{
			name:       "accesslog",
			wantAccess: true,
			plain:      func(*slog.Logger) func(http.Handler) http.Handler { return accesslog.Handler(gen) },
			huma: func(*testing.T, huma.API, *slog.Logger) mwList {
				return mwList{accesslog.New(gen)}
			},
		},
		{
			name:   "recovery",
			panics: true,
			plain:  func(*slog.Logger) func(http.Handler) http.Handler { return recovery.Handler() },
			huma: func(t *testing.T, api huma.API, _ *slog.Logger) mwList {
				t.Helper()

				return mwList{recovery.New(api)}
			},
		},
		{
			name: "tracing",
			plain: func(*slog.Logger) func(http.Handler) http.Handler {
				return func(next http.Handler) http.Handler { return tracing.Handler(next) }
			},
			huma: func(*testing.T, huma.API, *slog.Logger) mwList {
				return mwList{tracing.New()}
			},
		},
		{
			name: "compression",
			huma: func(t *testing.T, _ huma.API, _ *slog.Logger) mwList {
				t.Helper()

				return mwList{compressMW(t)}
			},
		},
		{
			name:  "cleanpath",
			plain: func(*slog.Logger) func(http.Handler) http.Handler { return cleanpath.Handler() },
		},
		{name: "logging", wantAccess: true, plain: loggingPlain, huma: loggingHuma},
		{name: "full chain", panics: true, wantAccess: true, plain: fullPlain, huma: fullHuma},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if tt.plain != nil {
				t.Run("plain", func(t *testing.T) {
					t.Parallel()
					buf, l := newBufLogger()
					inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						if tt.panics {
							panic("boom")
						}
						w.WriteHeader(http.StatusOK)
					})
					serveNC(t, tt.plain(l)(inner), buf, l, tt.panics, tt.wantAccess)
				})
			}
			if tt.huma != nil {
				t.Run("huma", func(t *testing.T) {
					t.Parallel()
					buf, l := newBufLogger()
					router, api := adapterBuilders()["humago"]()
					api.UseMiddleware(tt.huma(t, api, l)...)
					huma.Get(api, pathNC, func(context.Context, *struct{}) (*listOut, error) {
						if tt.panics {
							panic("boom")
						}

						return &listOut{}, nil
					})
					serveNC(t, router, buf, l, tt.panics, tt.wantAccess)
				})
			}
		})
	}
}

func newBufLogger() (*logcapture.Buffer, *slog.Logger) {
	buf := &logcapture.Buffer{}

	return buf, slog.New(slog.NewJSONHandler(buf, nil))
}

// compressMW returns the compression middleware with its defaults.
func compressMW(t *testing.T) func(huma.Context, func(huma.Context)) {
	t.Helper()
	mw, err := compression.New()
	require.NoError(t, err)

	return mw
}

// serveNC sends a request whose context carries the state of logging.NewContext through h and checks the outcome.
func serveNC(t *testing.T, h http.Handler, buf *logcapture.Buffer, l *slog.Logger, panics, wantAccess bool) {
	t.Helper()
	wantStatus := http.StatusOK
	if panics {
		wantStatus = http.StatusInternalServerError
	}
	req := httptest.NewRequestWithContext(
		logging.NewContext(context.Background(), l),
		http.MethodGet,
		pathNC,
		http.NoBody,
	)
	rec := httptest.NewRecorder()
	require.NotPanics(t, func() { h.ServeHTTP(rec, req) })
	assert.Equal(t, wantStatus, rec.Code)
	lines := buf.Lines(t)
	if wantAccess {
		access := findMsg(lines, "request")
		require.NotNil(t, access, "the access log writes to the logger of the context")
		assert.Equal(t, genID, access["request_id"])
	}
	if panics {
		assert.NotNil(t, findMsg(lines, "panic recovered"))
	}
}

func loggingPlain(l *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return logging.Handler(
			accesslog.Handler(accesslog.WithRequestIDGenerator(genIDFunc))(next),
			logging.WithLogger(l),
		)
	}
}

func loggingHuma(_ *testing.T, _ huma.API, l *slog.Logger) mwList {
	return mwList{logging.New(logging.WithLogger(l)), accesslog.New(accesslog.WithRequestIDGenerator(genIDFunc))}
}

func fullPlain(*slog.Logger) func(http.Handler) http.Handler {
	gen := accesslog.WithRequestIDGenerator(genIDFunc)

	return func(next http.Handler) http.Handler {
		return cleanpath.Handler()(tracing.Handler(accesslog.Handler(gen)(recovery.Handler()(next))))
	}
}

func fullHuma(t *testing.T, api huma.API, _ *slog.Logger) mwList {
	t.Helper()

	return mwList{
		tracing.New(), accesslog.New(accesslog.WithRequestIDGenerator(genIDFunc)), recovery.New(api), compressMW(t),
	}
}

func genIDFunc() string { return genID }
