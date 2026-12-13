package recovery_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"

	"github.com/blackbirdworks/huma-middleware/middleware/recovery"
)

func ExampleNew() {
	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("example", "1.0.0"))
	// recovery.New(api) alone answers 500 in huma's error model and logs the panic.
	api.UseMiddleware(recovery.New(api,
		recovery.WithLogger(slog.New(slog.DiscardHandler)),
		recovery.WithHandler(func(ctx huma.Context, _ any) {
			ctx.SetStatus(http.StatusServiceUnavailable)
			_, _ = ctx.BodyWriter().Write([]byte("try again later"))
		}),
	))
	huma.Get(api, "/boom", func(context.Context, *struct{}) (*struct{}, error) { panic("something broke") })

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/boom", http.NoBody))
	fmt.Println(rec.Code, rec.Body.String())
	// Output: 503 try again later
}

func ExampleHandler() {
	h := recovery.Handler(recovery.WithLogger(slog.New(slog.DiscardHandler)))(
		http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("something broke") }))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", http.NoBody))
	fmt.Println(rec.Code)
	// Output: 500
}

// ExampleWithOnPanic counts the recovered panics and tells the ones that came after the response started.
func ExampleWithOnPanic() {
	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("example", "1.0.0"))
	api.UseMiddleware(recovery.New(api,
		recovery.WithLogger(slog.New(slog.DiscardHandler)),
		recovery.WithMaxValueRunes(16),
		recovery.WithOnPanic(func(_ context.Context, recovered any, responseStarted bool) {
			fmt.Println("panic:", recovered, "started:", responseStarted)
		}),
	))
	huma.Get(api, "/boom", func(context.Context, *struct{}) (*struct{}, error) { panic("something broke") })

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/boom", http.NoBody))
	fmt.Println(rec.Code)
	// Output:
	// panic: something broke started: false
	// 500
}

// ExampleHijacked tells the middleware that a handler took the connection over. The panic after the hijack writes
// no 500 onto the connection: the middleware closes it, and the client reads its raw answer and then the end.
func ExampleHijacked() {
	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("example", "1.0.0"))
	api.UseMiddleware(recovery.New(api, recovery.WithLogger(slog.New(slog.DiscardHandler))))
	api.UseMiddleware(func(ctx huma.Context, _ func(huma.Context)) {
		_, w := humago.Unwrap(ctx) // the adapter's way to the net/http writer
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			panic(err)
		}
		recovery.Hijacked(ctx, conn) // right after the hijack succeeded
		_, _ = rw.WriteString("raw answer\n")
		_ = rw.Flush()
		panic("something broke") // writes nothing on the connection, which is closed
	})
	huma.Get(api, "/upgrade", func(context.Context, *struct{}) (*struct{}, error) { return &struct{}{}, nil })

	srv := httptest.NewServer(mux)
	defer srv.Close()
	conn, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", srv.Listener.Addr().String())
	if err != nil {
		panic(err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = conn.Write([]byte("GET /upgrade HTTP/1.1\r\nHost: example\r\n\r\n"))
	all, err := io.ReadAll(conn) // returns at the end of the connection
	fmt.Printf("%q %v\n", all, err)
	// Output: "raw answer\n" <nil>
}
