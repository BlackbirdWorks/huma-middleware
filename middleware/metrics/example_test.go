package metrics_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/blackbirdworks/huma-middleware/middleware/metrics"
)

// ExampleHandler counts the requests of a mux by status, method, host and route.
func ExampleHandler() {
	reg := prometheus.NewRegistry()

	mw, err := metrics.Handler(reg, metrics.WithSubsystem("api"))
	if err != nil {
		panic(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /items/{id}", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })

	// the mux sets the pattern of the request: mw wraps it, so it sees the route that served the request
	handler := mw(mux)
	handler.ServeHTTP(httptest.NewRecorder(),
		httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/items/42", http.NoBody))

	families, _ := reg.Gather()
	for _, family := range families {
		if family.GetName() == "api_requests_total" {
			for _, l := range family.GetMetric()[0].GetLabel() {
				fmt.Printf("%s=%s ", l.GetName(), l.GetValue())
			}
		}
	}

	fmt.Println()
	// Output: code=200 host=example.com method=GET url=/items/:id
}
