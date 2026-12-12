package logging_test

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"

	"github.com/blackbirdworks/huma-middleware/middleware/logging"
)

type userKey struct{}

func dropNoise(_ []string, a slog.Attr) slog.Attr {
	switch a.Key {
	case slog.TimeKey, "duration", "remote_addr", "operation_id", "user_agent", "response_size":
		return slog.Attr{}
	default:
		return a
	}
}

func ExampleNew() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{ReplaceAttr: dropNoise}))

	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("example", "1.0.0"))
	// logging.New() alone logs to slog.Default().
	api.UseMiddleware(logging.New(
		logging.WithLogger(logger),
		logging.WithEnrichLogs(func(ctx huma.Context, l *slog.Logger) *slog.Logger {
			return l.With(slog.String("req", ctx.Header("X-Correlation-ID")))
		}),
	))
	huma.Get(api, "/users", func(ctx context.Context, _ *struct{}) (*struct{}, error) {
		logging.FromContext(ctx).InfoContext(ctx, "loading user")

		return &struct{}{}, nil
	})

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/users", http.NoBody)
	req.Header.Set("X-Correlation-ID", "abc")
	mux.ServeHTTP(httptest.NewRecorder(), req)
	// Output:
	// level=INFO msg="loading user" req=abc method=GET route=/users
}

// ExampleWithEnrichLogs adds a request ID taken from a header and a user ID
// taken from the context to every log record of the request.
func ExampleWithEnrichLogs() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{ReplaceAttr: dropNoise}))

	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("example", "1.0.0"))
	// Authentication runs first and stores the user in the context.
	api.UseMiddleware(func(ctx huma.Context, next func(huma.Context)) {
		next(huma.WithValue(ctx, userKey{}, "u-7"))
	})
	api.UseMiddleware(logging.New(
		logging.WithLogger(logger),
		logging.WithEnrichLogs(func(ctx huma.Context, l *slog.Logger) *slog.Logger {
			user, _ := ctx.Context().Value(userKey{}).(string)

			return l.With(slog.String("req", ctx.Header("X-Correlation-ID")), slog.String("user", user))
		}),
	))
	huma.Get(api, "/users/{id}", func(ctx context.Context, _ *struct {
		ID string `path:"id"`
	}) (*struct{}, error) {
		logging.FromContext(ctx).InfoContext(ctx, "loading user")

		return &struct{}{}, nil
	})

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/users/7", http.NoBody)
	req.Header.Set("X-Correlation-ID", "abc")
	mux.ServeHTTP(httptest.NewRecorder(), req)
	// Output:
	// level=INFO msg="loading user" req=abc user=u-7 method=GET route=/users/{id}
}

// ExampleWithStats counts the request loggers that were built: a request that logs nothing builds none.
func ExampleWithStats() {
	var stats logging.Stats

	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("example", "1.0.0"))
	api.UseMiddleware(logging.New(logging.WithLogger(slog.New(slog.DiscardHandler)), logging.WithStats(&stats)))
	huma.Get(api, "/quiet", func(context.Context, *struct{}) (*struct{}, error) { return &struct{}{}, nil })
	huma.Get(api, "/noisy", func(ctx context.Context, _ *struct{}) (*struct{}, error) {
		logging.FromContext(ctx).InfoContext(ctx, "hello")

		return &struct{}{}, nil
	})

	for _, path := range []string{"/quiet", "/noisy", "/noisy"} {
		mux.ServeHTTP(
			httptest.NewRecorder(),
			httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, http.NoBody),
		)
	}
	fmt.Println("loggers built:", stats.LoggersBuilt())
	// Output:
	// loggers built: 2
}
