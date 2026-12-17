package notify

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var notificationsPending = promauto.NewGauge(
	prometheus.GaugeOpts{
		Name: "sasso_notifications_pending",
		Help: "Number of notifications waiting to be sent at the start of the last notification worker cycle.",
	},
)
