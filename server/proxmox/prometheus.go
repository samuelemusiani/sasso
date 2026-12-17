package proxmox

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	workerDurationBuckets = []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600}

	workerStepDuration = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "sasso_worker_step_duration_seconds",
			Help:    "Duration of each step of the Proxmox worker cycle.",
			Buckets: workerDurationBuckets,
		}, []string{"step"})

	workerCycleDuration = promauto.NewHistogram(
		prometheus.HistogramOpts{
			Name:    "sasso_worker_cycle_duration_seconds",
			Help:    "Duration of a complete Proxmox worker cycle.",
			Buckets: workerDurationBuckets,
		})

	workerLastCycle = promauto.NewGauge(
		prometheus.GaugeOpts{
			Name: "sasso_worker_last_cycle_timestamp_seconds",
			Help: "Unix time at which the last complete Proxmox worker cycle finished.",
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
