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

var requestDuration = promauto.NewHistogramVec(
	prometheus.HistogramOpts{
		Name:    "sasso_http_request_duration_seconds",
		Help:    "Duration of HTTP requests handled by the server.",
		Buckets: []float64{0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
	}, []string{"method", "code", "route"},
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

			code := ww.Status()
			if code == 0 {
				code = http.StatusOK
			}

			method := r.Method
			switch method {
			case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions:
			default:
				method = "other"
			}

			requestDuration.WithLabelValues(method, strconv.Itoa(code), path).Observe(time.Since(now).Seconds())
		}()

		next.ServeHTTP(ww, r)
	}

	return http.HandlerFunc(fn)
}
