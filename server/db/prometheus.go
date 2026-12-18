package db

import (
	"database/sql/driver"
	"errors"
	"net"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"gorm.io/gorm"
)

var dbErrors = promauto.NewCounterVec(
	prometheus.CounterOpts{
		Name: "sasso_db_errors_total",
		Help: "Total number of database errors by PostgreSQL SQLSTATE code, or timeout, connection or other for errors without one.",
	},
	[]string{"code"},
)

// ErrorMetricsPlugin is a GORM plugin that counts database errors for
// Prometheus.
type ErrorMetricsPlugin struct{}

func (*ErrorMetricsPlugin) Name() string {
	return "gorm:error_metrics"
}

func (p *ErrorMetricsPlugin) Initialize(db *gorm.DB) error {
	for _, code := range []string{"timeout", "connection", "other"} {
		dbErrors.WithLabelValues(code).Add(0)
	}

	cb := db.Callback()

	return errors.Join(
		cb.Create().After("*").Register("metrics:after_create", p.after),
		cb.Query().After("*").Register("metrics:after_query", p.after),
		cb.Update().After("*").Register("metrics:after_update", p.after),
		cb.Delete().After("*").Register("metrics:after_delete", p.after),
		cb.Row().After("*").Register("metrics:after_row", p.after),
		cb.Raw().After("*").Register("metrics:after_raw", p.after),
	)
}

func (*ErrorMetricsPlugin) after(db *gorm.DB) {
	if db.Error == nil || errors.Is(db.Error, gorm.ErrRecordNotFound) {
		return
	}

	var (
		stateErr interface{ SQLState() string }
		netErr   net.Error
	)

	code := "other"

	switch {
	case errors.As(db.Error, &stateErr):
		code = stateErr.SQLState()
	case errors.As(db.Error, &netErr):
		code = "connection"
		if netErr.Timeout() {
			code = "timeout"
		}
	case errors.Is(db.Error, driver.ErrBadConn):
		code = "connection"
	}

	dbErrors.WithLabelValues(code).Inc()
}
