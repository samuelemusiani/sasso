package proxmox

import (
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var (
	durationBuckets = []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600}

	workerStepDuration = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "sasso_worker_step_duration_seconds",
			Help:    "Duration of each step of the Proxmox worker cycle.",
			Buckets: durationBuckets,
		}, []string{"step"})

	workerCycleDuration = promauto.NewHistogram(
		prometheus.HistogramOpts{
			Name:    "sasso_worker_cycle_duration_seconds",
			Help:    "Duration of a complete Proxmox worker cycle.",
			Buckets: durationBuckets,
		})

	workerLastCycle = promauto.NewGauge(
		prometheus.GaugeOpts{
			Name: "sasso_worker_last_cycle_timestamp_seconds",
			Help: "Unix time at which the last complete Proxmox worker cycle finished.",
		})

	proxmoxRequestDuration = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "sasso_proxmox_api_request_duration_seconds",
			Help:    "Duration of Proxmox API requests by HTTP method and status code, or code error when no response was received.",
			Buckets: durationBuckets,
		}, []string{"method", "code"})

	proxmoxTasks = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "sasso_proxmox_tasks_total",
			Help: "Total number of Proxmox tasks the server waited for, by result: ok, warnings or failed.",
		}, []string{"result"})

	proxmoxReachable = promauto.NewGauge(
		prometheus.GaugeOpts{
			Name: "sasso_proxmox_reachable",
			Help: "Whether the last Proxmox version check succeeded (1) or failed (0).",
		})

	vmsGauge = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "sasso_vms",
			Help: "Number of VMs by status.",
		}, []string{"status"})

	interfacesGauge = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "sasso_interfaces",
			Help: "Number of VM interfaces by status.",
		}, []string{"status"})

	vnetsGauge = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "sasso_vnets",
			Help: "Number of VNets by status.",
		}, []string{"status"})

	portForwardsGauge = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "sasso_port_forwards",
			Help: "Number of port forwards by approval status.",
		}, []string{"status"})
)

func workerStepDurationObserve(step string, f func()) {
	now := time.Now()

	defer func() {
		workerStepDuration.WithLabelValues(step).Observe(time.Since(now).Seconds())
	}()

	f()
}

func instrumentTransport(next http.RoundTripper) http.RoundTripper {
	return promhttp.RoundTripperFunc(func(r *http.Request) (*http.Response, error) {
		now := time.Now()
		resp, err := next.RoundTrip(r)

		code := "error"
		if err == nil {
			code = strconv.Itoa(resp.StatusCode)
		}

		proxmoxRequestDuration.WithLabelValues(r.Method, code).Observe(time.Since(now).Seconds())

		return resp, err
	})
}
