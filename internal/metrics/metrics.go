// Package metrics holds the Prometheus metrics shared by the router and the
// VPN: both reconcile the host to the state of the server in cycles, and are
// told apart by the job label of the scrape.
package metrics

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const (
	StageFetch = "fetch"
	StageApply = "apply"

	ActionAdd    = "add"
	ActionRemove = "remove"
	// ActionFix is an object that was on the host but differed from the server
	// and was corrected
	ActionFix = "fix"
)

var (
	lastSuccess = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "sasso_reconcile_last_success_timestamp_seconds",
			Help: "Unix time of the last cycle that reconciled the part without errors, 0 if none since start.",
		}, []string{"part"},
	)

	errorsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "sasso_reconcile_errors_total",
			Help: "Total number of failed reconcile steps.",
		}, []string{"part", "stage"},
	)

	changesTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "sasso_reconcile_changes_total",
			Help: "Total number of changes made to the host.",
		}, []string{"object", "action"},
	)

	invalidObjects = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "sasso_reconcile_invalid_objects",
			Help: "Number of objects from the server skipped as invalid in the last cycle.",
		}, []string{"object"},
	)

	hostObjects = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "sasso_reconcile_host_objects",
			Help: "Number of objects on the host, as read in the last cycle before reconciling.",
		}, []string{"object"},
	)
)

// Init creates the series of every part, stage and host object with zero
// values, so that they exist before the first success, error or change
func Init(parts, stages, objects []string) {
	for _, p := range parts {
		lastSuccess.WithLabelValues(p).Set(0)

		for _, s := range stages {
			errorsTotal.WithLabelValues(p, s).Add(0)
		}
	}

	for _, o := range objects {
		for _, a := range []string{ActionAdd, ActionRemove, ActionFix} {
			changesTotal.WithLabelValues(o, a).Add(0)
		}
	}
}

func Success(part string) {
	lastSuccess.WithLabelValues(part).SetToCurrentTime()
}

func Error(part, stage string) {
	errorsTotal.WithLabelValues(part, stage).Inc()
}

func Change(object, action string) {
	changesTotal.WithLabelValues(object, action).Inc()
}

func SetInvalid(object string, n int) {
	invalidObjects.WithLabelValues(object).Set(float64(n))
}

func SetHost(object string, n int) {
	hostObjects.WithLabelValues(object).Set(float64(n))
}

// Serve serves the metrics on ln until ctx is done
func Serve(ctx context.Context, ln net.Listener) error {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)

	go func() { errCh <- srv.Serve(ln) }()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	err := srv.Shutdown(shutdownCtx)
	if err != nil {
		return err
	}

	if err := <-errCh; !errors.Is(err, http.ErrServerClosed) {
		return err
	}

	return nil
}
