package db

import (
	"errors"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"gorm.io/gorm"
)

const (
	PromErrorTypeConnectionRefused = "connection_refused"
	PromErrorTypeConnectionError   = "connection_error"
	PromErrorTypeTimeout           = "timeout"
	PromErrorTypeDuplicateKey      = "duplicate_key"
	PromErrorTypeOther             = "other"
)

var (
	promAllErrorTypes = []string{
		PromErrorTypeConnectionRefused,
		PromErrorTypeConnectionError,
		PromErrorTypeTimeout,
		PromErrorTypeDuplicateKey,
		PromErrorTypeOther,
	}

	gormErrors = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "sasso_db_errors_total",
			Help: "Total number of database errors.",
		},
		[]string{"error_type"},
	)
)

// ErrorMetricsPlugin is a GORM plugin that collects metrics on database errors
// and classifies them into categories for Prometheus.
type ErrorMetricsPlugin struct{}

func (*ErrorMetricsPlugin) Name() string {
	return "gorm:error_metrics"
}

func (p *ErrorMetricsPlugin) Initialize(db *gorm.DB) error {
	// Initialize metrics with 0 in order to have them available in Prometheus
	// even if no errors have occurred yet.
	for _, errType := range promAllErrorTypes {
		gormErrors.WithLabelValues(errType).Add(0)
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
	if db.Error != nil && !errors.Is(db.Error, gorm.ErrRecordNotFound) {
		var errorType string

		errStr := db.Error.Error()
		switch {
		case strings.Contains(errStr, "connection refused"):
			errorType = PromErrorTypeConnectionRefused
		case strings.Contains(errStr, "dial error"):
			errorType = PromErrorTypeConnectionError
		case strings.Contains(errStr, "timeout"):
			errorType = PromErrorTypeTimeout
		case strings.Contains(errStr, "duplicate key"):
			errorType = PromErrorTypeDuplicateKey
		default:
			errorType = PromErrorTypeOther
		}

		gormErrors.WithLabelValues(errorType).Inc()
	}
}
