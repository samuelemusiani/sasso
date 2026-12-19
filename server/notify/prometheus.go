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
			Help: "Total number of notification delivery outcomes per channel. The result is success, deferred (kept pending to retry after an error not caused by the recipient), failure (given up) or expired (pending for more than 24 h).",
		}, []string{"channel", "result"},
	)

	notificationChannelPaused = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "sasso_notification_channel_paused",
			Help: "1 while sending on the channel is paused after a delivery error not caused by the recipient.",
		}, []string{"channel"},
	)
)
