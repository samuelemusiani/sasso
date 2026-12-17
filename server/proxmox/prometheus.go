package proxmox

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	workerStepDuration = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "sasso_worker_step_duration_seconds",
			Help:    "Duration of each step of the Proxmox worker cycle.",
			Buckets: prometheus.ExponentialBuckets(0.001, 2, 15),
		}, []string{"step"})

	workerCycleDuration = promauto.NewHistogram(
		prometheus.HistogramOpts{
			Name:    "sasso_worker_cycle_duration_seconds",
			Help:    "Duration of a complete Proxmox worker cycle.",
			Buckets: prometheus.ExponentialBuckets(0.032, 2, 14),
		})

	objectCount = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "sasso_object",
			Help: "Number of objects in the system.",
		}, []string{"object", "status"})
)

func workerStepDurationObserve(step string, f func()) {
	now := time.Now()

	defer func() {
		workerStepDuration.WithLabelValues(step).Observe(time.Since(now).Seconds())
	}()

	f()
}

func objectCountSet(object, status string, count int64) {
	objectCount.WithLabelValues(object, status).Set(float64(count))
}
