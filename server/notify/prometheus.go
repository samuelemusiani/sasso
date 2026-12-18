package notify

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	notificationsPending = promauto.NewGauge(
		prometheus.GaugeOpts{
			Name: "sasso_notifications_pending",
			Help: "Number of notifications waiting to be sent at the start of the last notification worker cycle.",
		},
	)

	notificationDeliveries = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "sasso_notification_deliveries_total",
			Help: "Total number of notifications sent per channel. The result is failure if any recipient or Telegram bot could not be reached.",
		}, []string{"channel", "result"},
	)
)
