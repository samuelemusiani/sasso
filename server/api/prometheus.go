package api

import (
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	httpRequestsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "sasso_http_requests_total",
			Help: "Total number of HTTP requests.",
		}, []string{"method", "code", "path"},
	)

	requestDuration = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "sasso_http_request_duration_seconds",
			Help:    "Histogram of latencies for HTTP requests.",
			Buckets: prometheus.ExponentialBuckets(0.001, 2, 15),
		}, []string{"method", "code", "path"},
	)
)

// prometheusHandler labels each request with the pattern of the route that
// served it, e.g. /api/vm/{vmid}/start, so the number of labels stays bounded.
// Requests no route matched get the pattern of their mount point, e.g. /api/*,
// or "unmatched" if they were answered before any routing (heartbeat) or
// matched no mount point.
func prometheusHandler(next http.Handler) http.Handler {
	fn := func(w http.ResponseWriter, r *http.Request) {
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		rctx := chi.RouteContext(r.Context())
		now := time.Now()

		defer func() {
			path := rctx.RoutePattern()
			if path == "" {
				path = "unmatched"
			}

			ls := []string{r.Method, strconv.Itoa(ww.Status()), path}
			httpRequestsTotal.WithLabelValues(ls...).Inc()
			requestDuration.WithLabelValues(ls...).Observe(time.Since(now).Seconds())
		}()

		next.ServeHTTP(ww, r)
	}

	return http.HandlerFunc(fn)
}
